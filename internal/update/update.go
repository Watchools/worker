// Package update replaces the running worker binary with a GitHub release of
// it. A download is verified against the release's checksums.txt before it
// touches the installed binary, and any failure leaves that binary as it was.
// Restarting the service onto the new binary is the caller's job.
package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/watchools/worker/internal/version"
)

const (
	// DefaultAPIURL is the GitHub API root of the worker's repository.
	DefaultAPIURL = "https://api.github.com/repos/Watchools/worker"

	// DefaultBaseURL is where a tag's assets live, as <base>/<tag>/<asset>.
	DefaultBaseURL = "https://github.com/Watchools/worker/releases/download"

	checksumsAsset = "checksums.txt"
	dockerMarker   = ".dockerenv"
	maxMetadata    = 1 << 20
	httpTimeout    = 10 * time.Minute

	identifierChars = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ-"
)

var (
	// ErrNoNewer is a latest release that is not newer than the running
	// build. Naming the version explicitly installs it anyway.
	ErrNoNewer = errors.New("update: no newer release")

	// ErrDocker is a worker running in a container, whose binary is the
	// image's and is replaced by pulling a new image.
	ErrDocker = errors.New("update: running in Docker; update the image instead: docker pull ghcr.io/watchools/worker")

	// ErrChecksum is a download whose sha256 does not match the release's
	// checksums.txt, or a checksums.txt that does not list the asset.
	ErrChecksum = errors.New("update: checksum mismatch")

	// ErrDevBuild is a build without a release version, which cannot tell
	// whether a release is newer; it updates only to a named version.
	ErrDevBuild = errors.New("update: this build has no release version; name one with --version")
)

// Options configures Run. The zero value updates the running executable to
// the latest stable release.
type Options struct {
	// Version is the release to install, with or without the leading v. It
	// skips the latest-release lookup and allows a downgrade or a reinstall.
	Version string

	// Current is the running build's version; empty means version.Version.
	Current string

	// Check resolves the release and compares it without downloading.
	Check bool

	// Target is the binary to replace; empty means os.Executable(). A
	// symlink is followed, so the link keeps pointing at the new binary.
	Target string

	// APIURL is the repository's API root; empty means DefaultAPIURL.
	APIURL string

	// BaseURL is the release download root; empty means DefaultBaseURL.
	BaseURL string

	// HTTPClient makes every request; nil means a client with a 10 minute
	// timeout.
	HTTPClient *http.Client

	// FS is the filesystem root searched for the /.dockerenv marker; nil
	// means os.DirFS("/").
	FS fs.FS
}

// Result is what Run resolved. To is the release tag, set as soon as it is
// known, so an ErrNoNewer result still names the latest release.
type Result struct {
	From    string
	To      string
	Updated bool
}

// Run resolves one release tag and, unless opts.Check, installs that tag's
// binary for this platform over the target. Errors wrap ErrDocker,
// ErrDevBuild, ErrNoNewer or ErrChecksum where one applies; on every error
// the target is left untouched.
func Run(ctx context.Context, opts Options) (Result, error) {
	opts = opts.withDefaults()
	result := Result{
		From: opts.Current,
	}

	// 1. A container's binary belongs to its image.
	if err := refuseDocker(opts.FS); err != nil {
		return result, err
	}

	// 2. Without a release version there is nothing to compare a latest
	// release against, so a dev build moves only to a named version.
	current, currentErr := parse(opts.Current)
	if opts.Version == "" && currentErr != nil {
		return result, fmt.Errorf("%w (running %q)", ErrDevBuild, opts.Current)
	}

	asset, err := AssetName(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return result, err
	}

	// 3. Resolve one tag; both downloads below name it, so the binary and
	// its checksum always come from the same release.
	tag, wanted, err := resolveTag(ctx, opts)
	if err != nil {
		return result, err
	}

	result.To = tag

	if opts.Version == "" && wanted.compare(current) <= 0 {
		return result, fmt.Errorf("%w: latest is %s, running %s", ErrNoNewer, tag, opts.Current)
	}

	if opts.Check {
		return result, nil
	}

	// 4. Stage the verified binary beside the target, then swap it in.
	target, err := filepath.EvalSymlinks(opts.Target)
	if err != nil {
		return result, fmt.Errorf("update: resolve %s: %w", opts.Target, err)
	}

	staged, err := stage(ctx, opts, tag, asset, target)
	if err != nil {
		return result, err
	}

	if err := replace(staged, target); err != nil {
		return result, errors.Join(err, removeStaged(staged))
	}

	result.Updated = true

	return result, nil
}

// AssetName is the release asset built for goos and goarch, as
// scripts/cross-build.sh names it. A platform no release ships is an error.
func AssetName(goos string, goarch string) (string, error) {
	arch := goarch
	if goarch == "arm" {
		arch = "armv7"
	}

	name := "watchools-worker-" + goos + "-" + arch

	switch name {
	case "watchools-worker-darwin-amd64",
		"watchools-worker-darwin-arm64",
		"watchools-worker-linux-amd64",
		"watchools-worker-linux-arm64",
		"watchools-worker-linux-armv7":
		return name, nil
	case "watchools-worker-windows-amd64":
		return name + ".exe", nil
	}

	return "", fmt.Errorf("update: no release is built for %s/%s", goos, goarch)
}

func (o Options) withDefaults() Options {
	if o.Current == "" {
		o.Current = version.Version
	}

	if o.APIURL == "" {
		o.APIURL = DefaultAPIURL
	}

	if o.BaseURL == "" {
		o.BaseURL = DefaultBaseURL
	}

	if o.HTTPClient == nil {
		o.HTTPClient = &http.Client{
			Timeout: httpTimeout,
		}
	}

	if o.FS == nil {
		o.FS = os.DirFS("/")
	}

	return o
}

func refuseDocker(root fs.FS) error {
	_, err := fs.Stat(root, dockerMarker)

	switch {
	case err == nil:
		return ErrDocker
	case errors.Is(err, fs.ErrNotExist):
		return nil
	default:
		return fmt.Errorf("update: look for /%s: %w", dockerMarker, err)
	}
}

// resolveTag is opts.Version as a tag, or the latest stable release's tag.
// Either is parsed as semver before it goes into a URL path.
func resolveTag(ctx context.Context, opts Options) (string, semver, error) {
	name := opts.Version

	if name == "" {
		latest, err := latestTag(ctx, opts)
		if err != nil {
			return "", semver{}, err
		}

		name = latest
	}

	parsed, err := parse(name)
	if err != nil {
		return "", semver{}, fmt.Errorf("update: release %q: %w", name, err)
	}

	return "v" + strings.TrimPrefix(name, "v"), parsed, nil
}

func latestTag(ctx context.Context, opts Options) (string, error) {
	body, err := get(ctx, opts.HTTPClient, opts.APIURL+"/releases/latest")
	if err != nil {
		return "", err
	}
	defer body.Close()

	var release struct {
		TagName string `json:"tag_name"`
	}

	if err := json.NewDecoder(io.LimitReader(body, maxMetadata)).Decode(&release); err != nil {
		return "", fmt.Errorf("update: decode the latest release: %w", err)
	}

	if release.TagName == "" {
		return "", errors.New("update: the latest release has no tag")
	}

	return release.TagName, nil
}

// stage downloads the asset into a temp file beside target, so the final
// rename stays on one filesystem, and returns its path once its sha256
// matched and its mode copies target's. On error nothing is left behind.
func stage(ctx context.Context, opts Options, tag string, asset string, target string) (string, error) {
	info, err := os.Stat(target)
	if err != nil {
		return "", fmt.Errorf("update: %w", err)
	}

	want, err := expectedSum(ctx, opts, tag, asset)
	if err != nil {
		return "", err
	}

	file, err := os.CreateTemp(filepath.Dir(target), "."+filepath.Base(target)+".update-*")
	if err != nil {
		return "", fmt.Errorf("update: stage beside %s: %w", target, err)
	}

	staged := file.Name()
	sum := sha256.New()

	err = download(ctx, opts, tag, asset, io.MultiWriter(file, sum))
	err = errors.Join(err, file.Sync(), file.Close())
	if err == nil {
		err = verify(asset, want, sum)
	}

	if err == nil {
		err = os.Chmod(staged, info.Mode().Perm())
	}

	if err != nil {
		return "", errors.Join(err, removeStaged(staged))
	}

	return staged, nil
}

func expectedSum(ctx context.Context, opts Options, tag string, asset string) (string, error) {
	body, err := get(ctx, opts.HTTPClient, opts.BaseURL+"/"+tag+"/"+checksumsAsset)
	if err != nil {
		return "", err
	}
	defer body.Close()

	sums, err := io.ReadAll(io.LimitReader(body, maxMetadata))
	if err != nil {
		return "", fmt.Errorf("update: read %s of %s: %w", checksumsAsset, tag, err)
	}

	// sha256sum writes "<hex>  <name>", and "<hex> *<name>" in binary mode.
	for line := range strings.Lines(string(sums)) {
		fields := strings.Fields(line)
		if len(fields) == 2 && strings.TrimPrefix(fields[1], "*") == asset {
			return strings.ToLower(fields[0]), nil
		}
	}

	return "", fmt.Errorf("%w: %s of %s does not list %s", ErrChecksum, checksumsAsset, tag, asset)
}

func download(ctx context.Context, opts Options, tag string, asset string, to io.Writer) error {
	body, err := get(ctx, opts.HTTPClient, opts.BaseURL+"/"+tag+"/"+asset)
	if err != nil {
		return err
	}
	defer body.Close()

	if _, err := io.Copy(to, body); err != nil {
		return fmt.Errorf("update: download %s of %s: %w", asset, tag, err)
	}

	return nil
}

func verify(asset string, want string, sum hash.Hash) error {
	got := hex.EncodeToString(sum.Sum(nil))
	if got != want {
		return fmt.Errorf("%w for %s: expected %s, got %s", ErrChecksum, asset, want, got)
	}

	return nil
}

// get returns the body of a 200 answer to a GET of url; the caller closes it.
func get(ctx context.Context, client *http.Client, url string) (io.ReadCloser, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("update: %w", err)
	}

	request.Header.Set("Accept", "application/vnd.github+json, application/octet-stream")

	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("update: %w", err)
	}

	if response.StatusCode != http.StatusOK {
		response.Body.Close()

		return nil, fmt.Errorf("update: GET %s: %s", url, response.Status)
	}

	return response.Body, nil
}

func removeStaged(staged string) error {
	if err := os.Remove(staged); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("update: remove %s: %w", staged, err)
	}

	return nil
}

// semver is a parsed vMAJOR.MINOR.PATCH[-PRERELEASE] tag.
type semver struct {
	core       [3]int
	prerelease []string
}

// parse reads a semver with or without the leading v. Build metadata is
// refused: no release tag carries it, and its + would need escaping in a URL.
func parse(raw string) (semver, error) {
	invalid := fmt.Errorf("not a semver version: %q", raw)
	core, prerelease, hasPrerelease := strings.Cut(strings.TrimPrefix(raw, "v"), "-")

	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return semver{}, invalid
	}

	var parsed semver

	for i, part := range parts {
		if !isNumeric(part) || (len(part) > 1 && part[0] == '0') {
			return semver{}, invalid
		}

		n, err := strconv.Atoi(part)
		if err != nil {
			return semver{}, invalid
		}

		parsed.core[i] = n
	}

	if !hasPrerelease {
		return parsed, nil
	}

	parsed.prerelease = strings.Split(prerelease, ".")
	for _, identifier := range parsed.prerelease {
		if identifier == "" || strings.Trim(identifier, identifierChars) != "" {
			return semver{}, invalid
		}

		if isNumeric(identifier) && len(identifier) > 1 && identifier[0] == '0' {
			return semver{}, invalid
		}
	}

	return parsed, nil
}

// compare is -1, 0 or 1 as v sorts before, with or after other, by semver
// precedence: a prerelease sorts before its release.
func (v semver) compare(other semver) int {
	for i := range v.core {
		if c := compareInts(v.core[i], other.core[i]); c != 0 {
			return c
		}
	}

	switch {
	case len(v.prerelease) == 0 && len(other.prerelease) == 0:
		return 0
	case len(v.prerelease) == 0:
		return 1
	case len(other.prerelease) == 0:
		return -1
	}

	for i := 0; i < len(v.prerelease) && i < len(other.prerelease); i++ {
		if c := compareIdentifiers(v.prerelease[i], other.prerelease[i]); c != 0 {
			return c
		}
	}

	return compareInts(len(v.prerelease), len(other.prerelease))
}

// compareIdentifiers orders numeric identifiers numerically and below any
// alphanumeric one, which sorts in ASCII order.
func compareIdentifiers(a string, b string) int {
	aNumeric, bNumeric := isNumeric(a), isNumeric(b)

	switch {
	case aNumeric && bNumeric:
		if c := compareInts(len(a), len(b)); c != 0 {
			return c
		}

		return strings.Compare(a, b)
	case aNumeric:
		return -1
	case bNumeric:
		return 1
	default:
		return strings.Compare(a, b)
	}
}

func compareInts(a int, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

func isNumeric(s string) bool {
	if s == "" {
		return false
	}

	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}

	return true
}
