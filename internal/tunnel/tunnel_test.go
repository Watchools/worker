package tunnel

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// fakeEnv, when set to a directory, turns the test binary into a fake
// cloudflared that records each start there.
const fakeEnv = "WATCHOOLS_FAKE_CLOUDFLARED"

const tokenOne = "tunnel-token-secret-one"

func TestMain(m *testing.M) {
	if dir := os.Getenv(fakeEnv); dir != "" {
		os.Exit(fakeCloudflared(dir))
	}

	os.Exit(m.Run())
}

// start is what the fake cloudflared recorded about one run.
type start struct {
	Args    []string `json:"args"`
	Token   string   `json:"token"`
	Metrics string   `json:"metrics"`
}

// fakeCloudflared records its argv and TUNNEL_TOKEN, prints a line carrying
// the token, then exits 1 when <dir>/exit exists, else serves /ready on the
// --metrics address (200 once <dir>/ready exists, 503 before) until killed.
func fakeCloudflared(dir string) int {
	args := os.Args[1:]
	metrics := ""

	if index := slices.Index(args, "--metrics"); index >= 0 && index+1 < len(args) {
		metrics = args[index+1]
	}

	record, _ := json.Marshal(start{Args: args, Token: os.Getenv("TUNNEL_TOKEN"), Metrics: metrics})

	file, err := os.OpenFile(filepath.Join(dir, "starts"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return 3
	}

	_, _ = file.Write(append(record, '\n'))
	_ = file.Close()

	fmt.Fprintf(os.Stderr, "INF starting tunnel with token %s\n", os.Getenv("TUNNEL_TOKEN"))

	if exists(filepath.Join(dir, "exit")) {
		return 1
	}

	// cloudflared drains its connections on SIGTERM; the fake records that it
	// was asked to, which a SIGKILL never lets it do.
	terminated := make(chan os.Signal, 1)
	signal.Notify(terminated, syscall.SIGTERM)

	go func() {
		<-terminated
		_ = os.WriteFile(filepath.Join(dir, "terminated"), nil, 0o600)
		os.Exit(0)
	}()

	listener, err := net.Listen("tcp", metrics)
	if err != nil {
		return 4
	}

	_ = http.Serve(listener, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = os.WriteFile(filepath.Join(dir, "probed"), nil, 0o600)

		if r.URL.Path == "/ready" && exists(filepath.Join(dir, "ready")) {
			w.WriteHeader(http.StatusOK)

			return
		}

		w.WriteHeader(http.StatusServiceUnavailable)
	}))

	return 5
}

func exists(path string) bool {
	_, err := os.Stat(path)

	return err == nil
}

// syncBuffer is a log sink safe to read while the supervisor writes.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

type harness struct {
	t          *testing.T
	dir        string
	logs       *syncBuffer
	supervisor *Supervisor

	mu    sync.Mutex
	waits []time.Duration
	// sleepAfter is how many waits return at once; later ones block until
	// the run is cancelled, so a crash loop cannot spin the test.
	sleepAfter int
}

func newHarness(t *testing.T) *harness {
	t.Helper()

	binary, err := os.Executable()
	if err != nil {
		t.Fatalf("Executable: %v", err)
	}

	h := &harness{
		t:          t,
		dir:        t.TempDir(),
		logs:       &syncBuffer{},
		sleepAfter: 1 << 30,
	}

	t.Setenv(fakeEnv, h.dir)

	h.supervisor = New(Config{
		Binary:     binary,
		Logger:     log.New(h.logs, "", 0),
		Wait:       h.wait,
		ReadyEvery: 10 * time.Millisecond,
	})
	t.Cleanup(h.supervisor.Stop)

	return h
}

func (h *harness) wait(ctx context.Context, d time.Duration) error {
	h.mu.Lock()
	h.waits = append(h.waits, d)
	block := len(h.waits) > h.sleepAfter
	h.mu.Unlock()

	if block {
		<-ctx.Done()

		return ctx.Err()
	}

	return ctx.Err()
}

func (h *harness) recordedWaits() []time.Duration {
	h.mu.Lock()
	defer h.mu.Unlock()

	return append([]time.Duration{}, h.waits...)
}

func (h *harness) touch(name string) {
	h.t.Helper()

	if err := os.WriteFile(filepath.Join(h.dir, name), nil, 0o600); err != nil {
		h.t.Fatalf("touch %s: %v", name, err)
	}
}

func (h *harness) starts() []start {
	h.t.Helper()

	file, err := os.Open(filepath.Join(h.dir, "starts"))
	if os.IsNotExist(err) {
		return nil
	}

	if err != nil {
		h.t.Fatalf("open starts: %v", err)
	}
	defer file.Close()

	var starts []start

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		var got start
		if err := json.Unmarshal(scanner.Bytes(), &got); err != nil {
			h.t.Fatalf("decode start %q: %v", scanner.Text(), err)
		}

		starts = append(starts, got)
	}

	return starts
}

// eventually polls done until it reports true, or fails the test.
func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}

		time.Sleep(5 * time.Millisecond)
	}
}

// answers reports whether anything still serves /ready on metrics.
func answers(metrics string) bool {
	client := &http.Client{Timeout: time.Second}

	response, err := client.Get("http://" + metrics + "/ready")
	if err != nil {
		return false
	}

	_ = response.Body.Close()

	return true
}

func TestACrashingCloudflaredIsRestartedWithBackoff(t *testing.T) {
	h := newHarness(t)
	h.touch("exit")
	h.sleepAfter = 8

	h.supervisor.Set(tokenOne)

	eventually(t, "eight restarts", func() bool {
		return len(h.recordedWaits()) > 8
	})

	want := []time.Duration{
		time.Second,
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		16 * time.Second,
		32 * time.Second,
		60 * time.Second,
		60 * time.Second,
	}

	if got := h.recordedWaits()[:8]; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("waits = %v, want %v", got, want)
	}

	if len(h.starts()) < 8 || h.supervisor.Ready() {
		t.Fatalf("starts = %d, ready %v; want at least 8 starts, never ready", len(h.starts()), h.supervisor.Ready())
	}
}

func TestReadyOnlyOnceReadyAnswers200AndTheTokenTravelsInTheEnvironment(t *testing.T) {
	h := newHarness(t)

	h.supervisor.Set(tokenOne)

	// 1. /ready answers 503: probed, not ready.
	eventually(t, "a /ready probe", func() bool {
		return exists(filepath.Join(h.dir, "probed"))
	})

	if h.supervisor.Ready() {
		t.Fatal("Ready() = true while /ready answers 503")
	}

	// 2. /ready answers 200: ready.
	h.touch("ready")
	eventually(t, "Ready()", h.supervisor.Ready)

	// 3. The exact command line, with the token only in the environment.
	starts := h.starts()
	if len(starts) != 1 {
		t.Fatalf("starts = %+v, want one", starts)
	}

	want := []string{
		"tunnel",
		"--no-autoupdate",
		"--protocol",
		"http2",
		"--metrics",
		starts[0].Metrics,
		"run",
	}

	host, _, err := net.SplitHostPort(starts[0].Metrics)
	if err != nil || host != "127.0.0.1" || !slices.Equal(starts[0].Args, want) {
		t.Fatalf("args = %q, want %q on 127.0.0.1", starts[0].Args, want)
	}

	if starts[0].Token != tokenOne || strings.Contains(strings.Join(starts[0].Args, " "), tokenOne) {
		t.Fatalf("start = %+v, want the token in TUNNEL_TOKEN only", starts[0])
	}

	// 4. cloudflared's own output reaches the log with the token redacted.
	eventually(t, "cloudflared output in the log", func() bool {
		return strings.Contains(h.logs.String(), "starting tunnel with token")
	})

	if strings.Contains(h.logs.String(), tokenOne) {
		t.Fatalf("logs leak the tunnel token: %q", h.logs.String())
	}
}

func TestATokenChangeRestartsAndStopEnds(t *testing.T) {
	h := newHarness(t)
	h.touch("ready")

	// 1. The first token runs until it is replaced.
	h.supervisor.Set(tokenOne)
	eventually(t, "the first tunnel ready", h.supervisor.Ready)

	first := h.starts()[0].Metrics

	h.supervisor.Set("tunnel-token-secret-two")
	if answers(first) {
		t.Fatal("the first cloudflared still runs after the token changed")
	}

	eventually(t, "the second tunnel ready", h.supervisor.Ready)

	starts := h.starts()
	if len(starts) != 2 || starts[1].Token != "tunnel-token-secret-two" {
		t.Fatalf("starts = %+v, want a second start with the new token", starts)
	}

	// 2. The same token again changes nothing.
	h.supervisor.Set("tunnel-token-secret-two")
	if len(h.starts()) != 2 || !answers(starts[1].Metrics) {
		t.Fatal("setting the same token restarted cloudflared")
	}

	// 3. Stop ends the process and readiness.
	h.supervisor.Stop()

	if answers(starts[1].Metrics) || h.supervisor.Ready() {
		t.Fatal("cloudflared still runs, or still reads ready, after Stop")
	}

	if len(h.recordedWaits()) != 0 {
		t.Fatalf("waits = %v, want no backoff for a deliberate restart", h.recordedWaits())
	}
}

func TestStopAsksCloudflaredToTerminateRatherThanKillingIt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no SIGTERM to deliver")
	}

	h := newHarness(t)
	h.supervisor.Set(tokenOne)

	eventually(t, "a /ready probe", func() bool {
		return exists(filepath.Join(h.dir, "probed"))
	})

	h.supervisor.Stop()

	if !exists(filepath.Join(h.dir, "terminated")) {
		t.Fatal("cloudflared was stopped without a SIGTERM")
	}
}

func TestAMissingBinaryLogsOnceAndIsNotRetried(t *testing.T) {
	h := newHarness(t)
	h.supervisor.config.Binary = filepath.Join(t.TempDir(), "cloudflared")

	h.supervisor.Set(tokenOne)
	eventually(t, "the missing binary logged", func() bool {
		return strings.Contains(h.logs.String(), "cloudflared")
	})

	h.supervisor.Set("tunnel-token-secret-two")
	h.supervisor.Stop()

	if got := strings.Count(h.logs.String(), "\n"); got != 1 || strings.Contains(h.logs.String(), "secret") {
		t.Fatalf("logs = %q, want one line and no token", h.logs.String())
	}

	if len(h.recordedWaits()) != 0 || h.supervisor.Ready() {
		t.Fatalf("waits = %v, ready %v; want no retry", h.recordedWaits(), h.supervisor.Ready())
	}
}
