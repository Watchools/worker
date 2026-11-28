package admin

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// fakeDaemon answers the verbs with canned values and counts the writes.
type fakeDaemon struct {
	mu       sync.Mutex
	status   StatusResponse
	code     string
	codeErr  error
	pairErr  error
	pairs    int
	unpairs  int
	unpairOK error
}

func (d *fakeDaemon) Status() StatusResponse {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.status
}

func (d *fakeDaemon) PairCode() (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.code, d.codeErr
}

func (d *fakeDaemon) Pair() error {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.pairs++

	return d.pairErr
}

func (d *fakeDaemon) Unpair() error {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.unpairs++

	return d.unpairOK
}

// socketPath is a socket path short enough for the ~104 byte sun_path limit
// of macOS, which a nested t.TempDir() can exceed.
func socketPath(t *testing.T) string {
	t.Helper()

	if runtime.GOOS == "windows" {
		t.Skip("unix socket semantics")
	}

	dir, err := os.MkdirTemp("", "wa")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}

	t.Cleanup(func() {
		_ = os.RemoveAll(dir)
	})

	return filepath.Join(dir, "admin.sock")
}

// serve listens on path and serves daemon until the test ends.
func serve(t *testing.T, path string, daemon Daemon) {
	t.Helper()

	listener, err := Listen(path)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}

	stop := Serve(listener, daemon, log.New(io.Discard, "", 0))
	t.Cleanup(stop)
}

func dial(t *testing.T, path string) *Client {
	t.Helper()

	client, err := Dial(context.Background(), []string{path})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}

	return client
}

func TestStatusRoundTripsOverTheSocketWithoutAToken(t *testing.T) {
	path := socketPath(t)
	want := StatusResponse{
		Phase:    "paired",
		Name:     "Living room Mac",
		Version:  "0.3.0",
		Protocol: 1,
		Roots: []string{
			"/media/movies",
		},
		Folders: 2,
		Remote: Remote{
			State: RemoteReady,
			Host:  "w-1.watchools.com",
		},
		LAN: []string{
			"http://192.168.1.20:8737",
		},
	}
	serve(t, path, &fakeDaemon{status: want})

	got, err := dial(t, path).Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}

	if got.Phase != want.Phase || got.Name != want.Name || got.Folders != 2 || got.Remote != want.Remote ||
		!slices.Equal(got.Roots, want.Roots) || !slices.Equal(got.LAN, want.LAN) || got.Protocol != 1 {
		t.Fatalf("status = %+v, want %+v", got, want)
	}

	raw := rawGet(t, path, "/status")
	if strings.Contains(strings.ToLower(raw), "token") {
		t.Fatalf("status body = %s, want no token key", raw)
	}
}

// rawGet is the body of GET path on the socket, read without the Client.
func rawGet(t *testing.T, socket, path string) string {
	t.Helper()

	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", socket)
			},
		},
	}

	response, err := client.Get("http://admin" + path)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer response.Body.Close()

	body, _ := io.ReadAll(response.Body)

	return string(body)
}

func TestPairCodeMapsTheDaemonsAnswers(t *testing.T) {
	path := socketPath(t)
	daemon := &fakeDaemon{code: "ABCD-EFGH"}
	serve(t, path, daemon)
	client := dial(t, path)

	code, err := client.PairCode(context.Background())
	if err != nil || code != "ABCD-EFGH" {
		t.Fatalf("PairCode = %q, %v; want ABCD-EFGH", code, err)
	}

	for _, sentinel := range []error{ErrDormant, ErrNotPairing} {
		daemon.mu.Lock()
		daemon.code, daemon.codeErr = "", sentinel
		daemon.mu.Unlock()

		if _, err := client.PairCode(context.Background()); !errors.Is(err, sentinel) {
			t.Fatalf("PairCode err = %v, want %v", err, sentinel)
		}
	}
}

func TestPairAndUnpairReachTheDaemonAndCarryItsFailure(t *testing.T) {
	path := socketPath(t)
	daemon := &fakeDaemon{}
	serve(t, path, daemon)
	client := dial(t, path)

	if err := client.Pair(context.Background()); err != nil {
		t.Fatalf("Pair: %v", err)
	}

	if err := client.Unpair(context.Background()); err != nil {
		t.Fatalf("Unpair: %v", err)
	}

	daemon.mu.Lock()
	daemon.unpairOK = errors.New("/worker: unexpected status 500")
	daemon.mu.Unlock()

	err := client.Unpair(context.Background())
	if err == nil || !strings.Contains(err.Error(), "unexpected status 500") {
		t.Fatalf("Unpair err = %v, want the daemon's failure", err)
	}

	daemon.mu.Lock()
	defer daemon.mu.Unlock()

	if daemon.pairs != 1 || daemon.unpairs != 2 {
		t.Fatalf("pairs %d, unpairs %d; want 1 and 2", daemon.pairs, daemon.unpairs)
	}
}

func TestTheWriteVerbsRefuseGET(t *testing.T) {
	path := socketPath(t)
	daemon := &fakeDaemon{}
	serve(t, path, daemon)

	rawGet(t, path, "/unpair")
	rawGet(t, path, "/pair")

	daemon.mu.Lock()
	defer daemon.mu.Unlock()

	if daemon.pairs != 0 || daemon.unpairs != 0 {
		t.Fatalf("a GET reached a write verb: pairs %d, unpairs %d", daemon.pairs, daemon.unpairs)
	}
}

func TestTheSocketModeKeepsOtherUsersOut(t *testing.T) {
	path := socketPath(t)
	serve(t, path, &fakeDaemon{})

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}

	want := fs.FileMode(0o600)
	if runtime.GOOS == "linux" {
		want = 0o660
	}

	if info.Mode()&fs.ModeSocket == 0 || info.Mode().Perm() != want {
		t.Fatalf("mode = %v, want a socket with %v", info.Mode(), want)
	}
}

func TestListenReplacesAStaleSocketButNotALiveOne(t *testing.T) {
	path := socketPath(t)

	// 1. A socket file left by a crashed worker answers nobody.
	stale, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	stale.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = stale.Close()

	serve(t, path, &fakeDaemon{})

	// 2. A second worker on the same path is refused, the first keeps it.
	if second, err := Listen(path); err == nil {
		_ = second.Close()
		t.Fatal("Listen on a live socket succeeded, want an error")
	}

	if _, err := dial(t, path).Status(context.Background()); err != nil {
		t.Fatalf("the first worker lost its socket: %v", err)
	}
}

func TestListenRefusesToReplaceAFileThatIsNotASocket(t *testing.T) {
	path := socketPath(t)
	if err := os.WriteFile(path, []byte("keep"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	if listener, err := Listen(path); err == nil {
		_ = listener.Close()
		t.Fatal("Listen replaced a regular file")
	}

	if raw, _ := os.ReadFile(path); string(raw) != "keep" {
		t.Fatalf("file = %q, want it untouched", raw)
	}
}

func TestDialKeepsTheCauseVisible(t *testing.T) {
	path := socketPath(t)

	// 1. Nothing listening.
	if _, err := Dial(context.Background(), []string{path}); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Dial err = %v, want fs.ErrNotExist", err)
	}

	if os.Geteuid() == 0 {
		t.Skip("root connects whatever the mode")
	}

	// 2. A socket this user may not connect to.
	serve(t, path, &fakeDaemon{})
	if err := os.Chmod(path, 0o000); err != nil {
		t.Fatalf("chmod: %v", err)
	}

	missing := filepath.Join(filepath.Dir(path), "missing.sock")

	_, err := Dial(context.Background(), []string{missing, path})
	if !errors.Is(err, syscall.EACCES) || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("Dial err = %v, want EACCES", err)
	}
}

func TestDialTakesTheFirstPathThatAnswers(t *testing.T) {
	path := socketPath(t)
	serve(t, path, &fakeDaemon{status: StatusResponse{Name: "second"}})

	missing := filepath.Join(filepath.Dir(path), "missing.sock")
	client, err := Dial(context.Background(), []string{missing, path})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if status, err := client.Status(ctx); err != nil || status.Name != "second" {
		t.Fatalf("Status = %+v, %v; want the worker on the second path", status, err)
	}
}

func TestDefaultListenPathPrefersTheRuntimeDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the pipe name is fixed on Windows")
	}

	t.Setenv("RUNTIME_DIRECTORY", "/run/watchools-worker")
	if got := DefaultListenPath("/var/lib/watchools-worker"); got != "/run/watchools-worker/admin.sock" {
		t.Fatalf("with $RUNTIME_DIRECTORY: %q", got)
	}

	t.Setenv("RUNTIME_DIRECTORY", "")
	if got := DefaultListenPath("/home/me/.watchools-worker"); got != "/home/me/.watchools-worker/admin.sock" {
		t.Fatalf("without $RUNTIME_DIRECTORY: %q", got)
	}
}

func TestDefaultPathsUseOnlyAnExplicitFlag(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the pipe name is fixed on Windows")
	}

	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory")
	}

	// A mistyped --admin must fail rather than reach the installed worker.
	if got := DefaultPaths("/tmp/custom.sock"); !slices.Equal(got, []string{"/tmp/custom.sock"}) {
		t.Fatalf("DefaultPaths with a flag = %q, want only the flag", got)
	}

	want := []string{
		"/run/watchools-worker/admin.sock",
		"/var/lib/watchools-worker/admin.sock",
		filepath.Join(home, ".watchools-worker", "admin.sock"),
	}

	if got := DefaultPaths(""); !slices.Equal(got, want) {
		t.Fatalf("DefaultPaths without a flag = %q, want %q", got, want)
	}
}
