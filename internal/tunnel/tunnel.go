// Package tunnel supervises the cloudflared connector that makes the worker
// reachable from outside the home through a Cloudflare Tunnel. The tunnel
// token reaches cloudflared through the TUNNEL_TOKEN environment variable
// only: never argv, never a log line, never the state file.
package tunnel

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	// protocol is the edge transport: http2 over TCP 7844 rather than the
	// default QUIC over UDP, which home routers and container networks drop
	// more often.
	protocol = "http2"

	defaultReadyEvery = time.Second
	readyTimeout      = 2 * time.Second
	maxBackoff        = 60 * time.Second
	redacted          = "[redacted]"

	// stopGrace is how long a cloudflared asked to stop may drain before it
	// is killed.
	stopGrace = 10 * time.Second
)

// Config wires a Supervisor.
type Config struct {
	// Binary is the cloudflared executable: a path, or a name looked up on
	// PATH.
	Binary string
	Logger *log.Logger
	// Wait sleeps d between restarts or until ctx ends, returning ctx's error
	// then. Nil sleeps for real.
	Wait func(ctx context.Context, d time.Duration) error
	// ReadyEvery is how often /ready is probed on the metrics address. Zero
	// is one second.
	ReadyEvery time.Duration
}

// Supervisor keeps one cloudflared running for the current token: it
// restarts a crashed connector with backoff (1 s doubling to 60 s), replaces
// it when the token changes and stops it on Stop. Ready reports whether the
// running connector has a registered edge connection. Set, Stop and Ready
// are safe for concurrent use.
type Supervisor struct {
	config Config
	log    *log.Logger
	wait   func(ctx context.Context, d time.Duration) error

	mu     sync.Mutex
	token  string
	cancel context.CancelFunc
	done   chan struct{}

	ready atomic.Bool
	// missing is set once a missing binary has been logged, so a worker
	// without cloudflared says so once and keeps serving the LAN.
	missing atomic.Bool
}

// New builds a Supervisor for config; it starts nothing until Set.
func New(config Config) *Supervisor {
	s := &Supervisor{
		config: config,
		log:    config.Logger,
		wait:   config.Wait,
	}

	if s.wait == nil {
		s.wait = sleep
	}

	if s.config.ReadyEvery <= 0 {
		s.config.ReadyEvery = defaultReadyEvery
	}

	return s
}

// Set runs cloudflared for token. The same token again is a no-op; another
// token stops the running connector (waiting for it to exit) and starts a
// new one; an empty token only stops.
func (s *Supervisor) Set(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if token == s.token {
		return
	}

	s.halt()
	s.token = token

	if token == "" {
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	s.cancel = cancel
	s.done = done

	go func() {
		defer close(done)

		s.run(ctx, token)
	}()
}

// Stop ends the running connector, if any, and waits for it to exit.
func (s *Supervisor) Stop() {
	s.Set("")
}

// Ready reports whether the current connector answers 200 on /ready, which
// cloudflared does once a connection to the Cloudflare edge is registered.
func (s *Supervisor) Ready() bool {
	return s.ready.Load()
}

// halt cancels the current run and waits for it. The caller holds s.mu.
func (s *Supervisor) halt() {
	if s.cancel == nil {
		return
	}

	s.cancel()
	<-s.done

	s.cancel = nil
	s.done = nil
	s.ready.Store(false)
}

// run starts cloudflared until ctx ends, restarting it with backoff after
// each exit. A connector that reached ready before it exited restarts after
// one second again. A missing binary ends the run: there is nothing to retry.
func (s *Supervisor) run(ctx context.Context, token string) {
	failures := 0

	for {
		wasReady, err := s.runOnce(ctx, token)
		if ctx.Err() != nil {
			return
		}

		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
			if s.missing.CompareAndSwap(false, true) {
				s.log.Printf("cloudflared is not available (%v); serving the LAN only.", err)
			}

			return
		}

		if wasReady {
			failures = 0
		}

		failures++
		delay := min(time.Second<<min(failures-1, 6), maxBackoff)
		s.log.Printf("cloudflared stopped: %v; restarting in %s.", err, delay)

		if s.wait(ctx, delay) != nil {
			return
		}
	}
}

// runOnce runs one cloudflared until it exits or ctx ends, probing /ready
// meanwhile. wasReady reports whether it ever answered 200.
func (s *Supervisor) runOnce(ctx context.Context, token string) (bool, error) {
	// 1. A free loopback port for the metrics server, which serves /ready.
	metrics, err := freeLoopback()
	if err != nil {
		return false, err
	}

	// 2. The token goes in the child's environment only; a TUNNEL_TOKEN the
	// worker inherited is overridden, because the last duplicate wins.
	command := exec.CommandContext(
		ctx,
		s.config.Binary,
		"tunnel",
		"--no-autoupdate",
		"--protocol",
		protocol,
		"--metrics",
		metrics,
		"run",
	)
	command.Env = append(os.Environ(), "TUNNEL_TOKEN="+token)
	command.Cancel = func() error {
		return terminate(command.Process)
	}
	command.WaitDelay = stopGrace

	output := &lineLogger{log: s.log, secret: token}
	command.Stdout = output
	command.Stderr = output

	if err := command.Start(); err != nil {
		return false, err
	}

	// 3. Probe until the process exits, then drop readiness before the
	// caller decides what comes next.
	probeCtx, stopProbe := context.WithCancel(ctx)
	probed := make(chan bool, 1)

	go func() {
		probed <- s.probe(probeCtx, metrics)
	}()

	err = command.Wait()
	stopProbe()
	wasReady := <-probed
	s.ready.Store(false)
	output.flush()

	return wasReady, err
}

// probe polls http://<metrics>/ready every ReadyEvery until ctx ends and
// mirrors the answer into s.ready. It reports whether any answer was 200.
func (s *Supervisor) probe(ctx context.Context, metrics string) bool {
	client := &http.Client{Timeout: readyTimeout}
	url := "http://" + metrics + "/ready"
	everReady := false

	for {
		ready := probeOnce(ctx, client, url)
		s.ready.Store(ready)
		everReady = everReady || ready

		if sleep(ctx, s.config.ReadyEvery) != nil {
			return everReady
		}
	}
}

func probeOnce(ctx context.Context, client *http.Client, url string) bool {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false
	}

	response, err := client.Do(request)
	if err != nil {
		return false
	}

	_ = response.Body.Close()

	return response.StatusCode == http.StatusOK
}

// terminate asks cloudflared to drain its edge connections and exit: SIGTERM
// where there is one. Windows delivers no signal but a kill, so there it
// kills at once.
func terminate(process *os.Process) error {
	if runtime.GOOS == "windows" {
		return process.Kill()
	}

	return process.Signal(syscall.SIGTERM)
}

// freeLoopback returns a 127.0.0.1 address with a port free right now.
func freeLoopback() (string, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}

	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		return "", err
	}

	return net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), nil
}

// lineLogger logs cloudflared's output line by line, with the token
// replaced. os/exec calls Write from one goroutine at a time when Stdout and
// Stderr are the same writer.
type lineLogger struct {
	log    *log.Logger
	secret string
	buf    []byte
}

func (l *lineLogger) Write(p []byte) (int, error) {
	l.buf = append(l.buf, p...)

	for {
		end := bytes.IndexByte(l.buf, '\n')
		if end < 0 {
			return len(p), nil
		}

		l.print(l.buf[:end])
		l.buf = l.buf[end+1:]
	}
}

// flush logs a last line that had no newline; the caller has waited for
// the process, so no Write runs concurrently.
func (l *lineLogger) flush() {
	if len(l.buf) > 0 {
		l.print(l.buf)
		l.buf = nil
	}
}

func (l *lineLogger) print(line []byte) {
	l.log.Print("cloudflared: " + strings.ReplaceAll(string(line), l.secret, redacted))
}

// sleep waits d or until ctx ends.
func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
