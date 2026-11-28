package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
)

const (
	oldBinary = "old binary bytes"
	newBinary = "new binary bytes"
)

// release is a fake GitHub: the latest-release API and one tag's assets.
type release struct {
	latest string
	tag    string
	body   string
	sums   string

	mu       sync.Mutex
	requests []string
}

func newRelease(t *testing.T, latest string, tag string) (*release, *httptest.Server) {
	t.Helper()

	sum := sha256.Sum256([]byte(newBinary))
	r := &release{
		latest: latest,
		tag:    tag,
		body:   newBinary,
		sums: fmt.Sprintf(
			"%s  watchools-worker-other-os\n%s  %s\n",
			strings.Repeat("0", 64),
			hex.EncodeToString(sum[:]),
			currentAsset(t),
		),
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		r.requests = append(r.requests, req.URL.Path)
		r.mu.Unlock()

		switch req.URL.Path {
		case "/api/releases/latest":
			fmt.Fprintf(w, `{"tag_name":%q,"name":"ignored"}`, r.latest)
		case "/download/" + r.tag + "/" + currentAsset(t):
			fmt.Fprint(w, r.body)
		case "/download/" + r.tag + "/checksums.txt":
			fmt.Fprint(w, r.sums)
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(server.Close)

	return r, server
}

func (r *release) paths() []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	return append([]string(nil), r.requests...)
}

func (r *release) requested(path string) bool {
	for _, p := range r.paths() {
		if p == path {
			return true
		}
	}

	return false
}

func currentAsset(t *testing.T) string {
	t.Helper()

	name, err := AssetName(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Fatalf("AssetName(%s, %s): %v", runtime.GOOS, runtime.GOARCH, err)
	}

	return name
}

func writeTarget(t *testing.T) string {
	t.Helper()

	target := filepath.Join(t.TempDir(), "watchools-worker")
	if err := os.WriteFile(target, []byte(oldBinary), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(target, 0o755); err != nil {
		t.Fatal(err)
	}

	return target
}

func options(server *httptest.Server, current string, target string) Options {
	return Options{
		Current:    current,
		Target:     target,
		APIURL:     server.URL + "/api",
		BaseURL:    server.URL + "/download",
		HTTPClient: server.Client(),
		FS:         fstest.MapFS{},
	}
}

func assertUntouched(t *testing.T, target string) {
	t.Helper()

	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}

	if string(got) != oldBinary {
		t.Fatalf("target = %q, want the old binary untouched", got)
	}

	assertOnlyTarget(t, target)
}

// assertOnlyTarget fails when Run left a temp file beside the target.
func assertOnlyTarget(t *testing.T, target string) {
	t.Helper()

	entries, err := os.ReadDir(filepath.Dir(target))
	if err != nil {
		t.Fatal(err)
	}

	if len(entries) != 1 || entries[0].Name() != filepath.Base(target) {
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}

		t.Fatalf("directory holds %v, want only %s", names, filepath.Base(target))
	}
}

func TestRunReplacesTheTargetAndKeepsItsMode(t *testing.T) {
	rel, server := newRelease(t, "v0.3.0", "v0.3.0")
	target := writeTarget(t)

	result, err := Run(context.Background(), options(server, "0.2.1", target))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	want := Result{
		From:    "0.2.1",
		To:      "v0.3.0",
		Updated: true,
	}
	if result != want {
		t.Fatalf("result = %+v, want %+v", result, want)
	}

	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}

	if string(got) != newBinary {
		t.Fatalf("target = %q, want the new binary", got)
	}

	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}

	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o755 {
		t.Fatalf("mode = %v, want 0755", info.Mode().Perm())
	}

	assertOnlyTarget(t, target)

	for _, path := range rel.paths() {
		if strings.Contains(path, "latest/download") {
			t.Fatalf("requested %s; downloads must name the resolved tag", path)
		}
	}
}

func TestRunChecksumMismatchLeavesTheTargetUntouched(t *testing.T) {
	rel, server := newRelease(t, "v0.3.0", "v0.3.0")
	rel.body = "tampered bytes"
	target := writeTarget(t)

	_, err := Run(context.Background(), options(server, "0.2.1", target))
	if !errors.Is(err, ErrChecksum) {
		t.Fatalf("err = %v, want ErrChecksum", err)
	}

	if !strings.Contains(err.Error(), currentAsset(t)) {
		t.Fatalf("err = %q, want it to name %s", err, currentAsset(t))
	}

	assertUntouched(t, target)
}

func TestRunRefusesWhenChecksumsDoNotListTheAsset(t *testing.T) {
	rel, server := newRelease(t, "v0.3.0", "v0.3.0")
	rel.sums = strings.Repeat("0", 64) + "  watchools-worker-other-os\n"
	target := writeTarget(t)

	_, err := Run(context.Background(), options(server, "0.2.1", target))
	if !errors.Is(err, ErrChecksum) {
		t.Fatalf("err = %v, want ErrChecksum", err)
	}

	if !strings.Contains(err.Error(), currentAsset(t)) {
		t.Fatalf("err = %q, want it to name %s", err, currentAsset(t))
	}

	assertUntouched(t, target)
}

func TestRunReturnsErrNoNewerWhenLatestIsOlder(t *testing.T) {
	rel, server := newRelease(t, "v0.2.1", "v0.2.1")
	target := writeTarget(t)

	result, err := Run(context.Background(), options(server, "0.3.0", target))
	if !errors.Is(err, ErrNoNewer) {
		t.Fatalf("err = %v, want ErrNoNewer", err)
	}

	if result.From != "0.3.0" || result.To != "v0.2.1" || result.Updated {
		t.Fatalf("result = %+v, want From 0.3.0, To v0.2.1, not updated", result)
	}

	if rel.requested("/download/v0.2.1/" + currentAsset(t)) {
		t.Fatal("downloaded the asset of an older release")
	}

	assertUntouched(t, target)
}

func TestRunReturnsErrNoNewerOnTheSameVersion(t *testing.T) {
	_, server := newRelease(t, "v0.2.1", "v0.2.1")
	target := writeTarget(t)

	_, err := Run(context.Background(), options(server, "0.2.1", target))
	if !errors.Is(err, ErrNoNewer) {
		t.Fatalf("err = %v, want ErrNoNewer", err)
	}

	assertUntouched(t, target)
}

func TestRunWithAnExplicitVersionDowngrades(t *testing.T) {
	rel, server := newRelease(t, "v0.3.0", "v0.1.0")
	target := writeTarget(t)
	opts := options(server, "0.2.1", target)
	opts.Version = "v0.1.0"

	result, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	if !result.Updated || result.To != "v0.1.0" {
		t.Fatalf("result = %+v, want updated to v0.1.0", result)
	}

	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}

	if string(got) != newBinary {
		t.Fatalf("target = %q, want the v0.1.0 binary", got)
	}

	if rel.requested("/api/releases/latest") {
		t.Fatal("asked for the latest release although --version named the tag")
	}
}

func TestRunAcceptsAnExplicitVersionWithoutThePrefix(t *testing.T) {
	_, server := newRelease(t, "v0.3.0", "v0.1.0")
	target := writeTarget(t)
	opts := options(server, "0.2.1", target)
	opts.Version = "0.1.0"

	result, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	if result.To != "v0.1.0" {
		t.Fatalf("To = %q, want v0.1.0", result.To)
	}
}

func TestRunRefusesAnInvalidExplicitVersion(t *testing.T) {
	rel, server := newRelease(t, "v0.3.0", "v0.3.0")
	target := writeTarget(t)
	opts := options(server, "0.2.1", target)
	opts.Version = "latest/../x"

	if _, err := Run(context.Background(), opts); err == nil {
		t.Fatal("Run accepted an invalid version")
	}

	if len(rel.paths()) != 0 {
		t.Fatalf("requested %v for an invalid version", rel.paths())
	}

	assertUntouched(t, target)
}

func TestRunRefusesInsideDocker(t *testing.T) {
	rel, server := newRelease(t, "v0.3.0", "v0.3.0")
	target := writeTarget(t)
	opts := options(server, "0.2.1", target)
	opts.FS = fstest.MapFS{
		".dockerenv": &fstest.MapFile{},
	}

	_, err := Run(context.Background(), opts)
	if !errors.Is(err, ErrDocker) {
		t.Fatalf("err = %v, want ErrDocker", err)
	}

	if !strings.Contains(err.Error(), "docker pull ghcr.io/watchools/worker") {
		t.Fatalf("err = %q, want the docker pull line", err)
	}

	if len(rel.paths()) != 0 {
		t.Fatalf("requested %v inside Docker", rel.paths())
	}

	assertUntouched(t, target)
}

func TestRunOnADevBuildRequiresAnExplicitVersion(t *testing.T) {
	rel, server := newRelease(t, "v0.3.0", "v0.3.0")
	target := writeTarget(t)

	_, err := Run(context.Background(), options(server, "dev", target))
	if !errors.Is(err, ErrDevBuild) {
		t.Fatalf("err = %v, want ErrDevBuild", err)
	}

	if rel.requested("/download/v0.3.0/" + currentAsset(t)) {
		t.Fatal("downloaded an asset for a dev build without --version")
	}

	assertUntouched(t, target)
}

func TestRunOnADevBuildWithAnExplicitVersionProceeds(t *testing.T) {
	_, server := newRelease(t, "v0.3.0", "v0.3.0")
	target := writeTarget(t)
	opts := options(server, "dev", target)
	opts.Version = "v0.3.0"

	result, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	if !result.Updated {
		t.Fatalf("result = %+v, want updated", result)
	}
}

func TestRunCheckReportsWithoutDownloading(t *testing.T) {
	rel, server := newRelease(t, "v0.3.0", "v0.3.0")
	target := writeTarget(t)
	opts := options(server, "0.2.1", target)
	opts.Check = true

	result, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	want := Result{
		From: "0.2.1",
		To:   "v0.3.0",
	}
	if result != want {
		t.Fatalf("result = %+v, want %+v", result, want)
	}

	if rel.requested("/download/v0.3.0/" + currentAsset(t)) {
		t.Fatal("Check downloaded the asset")
	}

	assertUntouched(t, target)
}

func TestRunFailsOnAMissingAsset(t *testing.T) {
	_, server := newRelease(t, "v0.3.0", "v0.2.9")
	target := writeTarget(t)

	_, err := Run(context.Background(), options(server, "0.2.1", target))
	if err == nil {
		t.Fatal("Run succeeded without the release's assets")
	}

	assertUntouched(t, target)
}

func TestAssetName(t *testing.T) {
	cases := []struct {
		goos   string
		goarch string
		want   string
	}{
		{"darwin", "amd64", "watchools-worker-darwin-amd64"},
		{"darwin", "arm64", "watchools-worker-darwin-arm64"},
		{"linux", "amd64", "watchools-worker-linux-amd64"},
		{"linux", "arm64", "watchools-worker-linux-arm64"},
		{"linux", "arm", "watchools-worker-linux-armv7"},
		{"windows", "amd64", "watchools-worker-windows-amd64.exe"},
	}

	for _, tc := range cases {
		got, err := AssetName(tc.goos, tc.goarch)
		if err != nil {
			t.Fatalf("AssetName(%s, %s): %v", tc.goos, tc.goarch, err)
		}

		if got != tc.want {
			t.Fatalf("AssetName(%s, %s) = %q, want %q", tc.goos, tc.goarch, got, tc.want)
		}
	}

	if _, err := AssetName("windows", "arm64"); err == nil {
		t.Fatal("AssetName accepted a platform no release ships")
	}
}

func TestCompare(t *testing.T) {
	cases := []struct {
		a    string
		b    string
		want int
	}{
		{"0.2.1", "v0.2.1", 0},
		{"v0.2.1", "v0.3.0", -1},
		{"v0.10.0", "v0.9.9", 1},
		{"v1.0.0", "v0.99.99", 1},
		{"v1.2.0-rc.1", "v1.2.0", -1},
		{"v1.2.0-rc.2", "v1.2.0-rc.10", -1},
		{"v1.2.0-rc.1", "v1.2.0-beta.1", 1},
		{"v0.2.1-3-gabcdef", "v0.2.1", -1},
	}

	for _, tc := range cases {
		a, err := parse(tc.a)
		if err != nil {
			t.Fatalf("parse(%q): %v", tc.a, err)
		}

		b, err := parse(tc.b)
		if err != nil {
			t.Fatalf("parse(%q): %v", tc.b, err)
		}

		if got := a.compare(b); got != tc.want {
			t.Fatalf("compare(%s, %s) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}

	for _, bad := range []string{"dev", "abc1234", "1.2", "v1.2.x", "v01.2.3", ""} {
		if _, err := parse(bad); err == nil {
			t.Fatalf("parse(%q) accepted a non-semver string", bad)
		}
	}
}
