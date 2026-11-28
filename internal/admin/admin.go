// Package admin is the worker's local control channel: a Unix socket (a
// named pipe on Windows) on which the running daemon answers status, its pair
// code, pair and unpair. It never listens on TCP, so nothing on the network
// can reach it, and no verb returns the worker token, a tunnel token or a
// cloud key.
package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"time"
)

// SocketName is the admin socket's file name inside its directory.
const SocketName = "admin.sock"

// WindowsServiceName is the Windows service that runs the worker as its
// virtual account NT SERVICE\WatchoolsWorker; the admin pipe grants that
// account's SID, and the service package registers the service under it.
const WindowsServiceName = "WatchoolsWorker"

const (
	readHeaderTimeout = 10 * time.Second
	maxBody           = 64 << 10

	// The error codes the verbs answer with.
	codeDormant    = "dormant"
	codeNotPairing = "not_pairing"
	codeFailed     = "failed"
)

var (
	// ErrDormant is the pair code of a worker the owner unpaired: it asks
	// the cloud for no code until Pair.
	ErrDormant = errors.New("admin: the worker is unpaired; pair it to get a code")

	// ErrNotPairing is the pair code of a worker that holds none: it is
	// paired, or still asking the cloud for one.
	ErrNotPairing = errors.New("admin: the worker has no pair code")
)

// RemoteState is how the worker stands on reaching it from outside the home.
type RemoteState string

const (
	// RemoteOff has no remote source: none configured, none provisioned, or
	// the owner turned remote access off.
	RemoteOff RemoteState = "off"
	// RemoteConnecting runs a tunnel that cloudflared has not reported ready.
	RemoteConnecting RemoteState = "connecting"
	// RemoteReady is reachable from outside: a ready tunnel or the owner's
	// reverse proxy.
	RemoteReady RemoteState = "ready"
)

// Remote is the worker's remote source.
type Remote struct {
	State RemoteState `json:"state"`
	// Host is the public host (host or host:port), empty when off.
	Host string `json:"host,omitempty"`
}

// StatusResponse is the answer of GET /status. It carries no secret.
type StatusResponse struct {
	// Phase is dormant, connecting, pairing or paired.
	Phase    string   `json:"phase"`
	Name     string   `json:"name"`
	Version  string   `json:"version"`
	Protocol int      `json:"protocol"`
	Roots    []string `json:"roots"`
	// Folders is how many folders the cloud assigned.
	Folders int    `json:"folders"`
	Remote  Remote `json:"remote"`
	// LAN is the http URLs the worker serves on the home network.
	LAN []string `json:"lan"`
}

// Daemon is what the verbs act on: the running worker. Pair and Unpair
// return once the worker has done what was asked; their errors reach the
// caller's message verbatim, so they must carry no secret.
type Daemon interface {
	Status() StatusResponse
	// PairCode is the user code while pairing, else ErrDormant or
	// ErrNotPairing.
	PairCode() (string, error)
	// Pair ends dormancy; a worker that is not dormant is left as it is.
	Pair() error
	// Unpair deletes the worker from the cloud, forgets the pairing and
	// makes the worker dormant; a dormant worker is left as it is.
	Unpair() error
}

// errorBody is every non-2xx answer.
type errorBody struct {
	Error   string `json:"error"`
	Message string `json:"message,omitempty"`
}

// Serve answers the verbs for daemon on listener and returns the func that
// stops it. A verb in flight when stop is called is cut off.
func Serve(listener net.Listener, daemon Daemon, logger *log.Logger) func() {
	server := &http.Server{
		Handler:           handler(daemon),
		ReadHeaderTimeout: readHeaderTimeout,
		ErrorLog:          logger,
	}

	go func() {
		if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			logger.Printf("Admin socket stopped: %v", err)
		}
	}()

	return func() {
		_ = server.Close()
	}
}

func handler(daemon Daemon) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, daemon.Status())
	})

	mux.HandleFunc("GET /pair-code", func(w http.ResponseWriter, _ *http.Request) {
		code, err := daemon.PairCode()

		switch {
		case errors.Is(err, ErrDormant):
			writeJSON(w, http.StatusConflict, errorBody{Error: codeDormant})
		case errors.Is(err, ErrNotPairing):
			writeJSON(w, http.StatusNotFound, errorBody{Error: codeNotPairing})
		case err != nil:
			writeFailure(w, err)
		default:
			writeJSON(w, http.StatusOK, pairCodeBody{UserCode: code})
		}
	})

	mux.HandleFunc("POST /pair", func(w http.ResponseWriter, _ *http.Request) {
		writeDone(w, daemon.Pair())
	})

	mux.HandleFunc("POST /unpair", func(w http.ResponseWriter, _ *http.Request) {
		writeDone(w, daemon.Unpair())
	})

	return mux
}

type pairCodeBody struct {
	UserCode string `json:"user_code"`
}

func writeDone(w http.ResponseWriter, err error) {
	if err != nil {
		writeFailure(w, err)

		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func writeFailure(w http.ResponseWriter, err error) {
	writeJSON(w, http.StatusInternalServerError, errorBody{
		Error:   codeFailed,
		Message: err.Error(),
	})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// Client calls the verbs of a running worker. It is safe for concurrent use.
type Client struct {
	http *http.Client
}

// Dial connects to the first of paths a worker answers on and returns a
// Client bound to it. When none answers, the error joins every path's
// failure, so errors.Is finds a permission failure (fs.ErrPermission,
// syscall.EACCES; ERROR_ACCESS_DENIED on Windows) or a missing socket
// (fs.ErrNotExist) among them.
func Dial(ctx context.Context, paths []string) (*Client, error) {
	var failures []error

	for _, path := range paths {
		conn, err := dialPath(ctx, path)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", path, err))

			continue
		}

		_ = conn.Close()

		return newClient(path), nil
	}

	return nil, fmt.Errorf("no worker answers on its admin socket: %w", errors.Join(failures...))
}

func newClient(path string) *Client {
	return &Client{
		http: &http.Client{
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return dialPath(ctx, path)
				},
			},
		},
	}
}

// Status is the worker's status.
func (c *Client) Status(ctx context.Context) (StatusResponse, error) {
	var status StatusResponse
	if err := c.do(ctx, http.MethodGet, "/status", &status); err != nil {
		return StatusResponse{}, err
	}

	return status, nil
}

// PairCode is the code to approve in the app, ErrDormant for a worker the
// owner unpaired, or ErrNotPairing for one that holds no code.
func (c *Client) PairCode(ctx context.Context) (string, error) {
	var body pairCodeBody
	if err := c.do(ctx, http.MethodGet, "/pair-code", &body); err != nil {
		return "", err
	}

	return body.UserCode, nil
}

// Pair ends the dormancy an Unpair began; the worker then asks the cloud for
// a pair code. A worker that is not dormant is left as it is.
func (c *Client) Pair(ctx context.Context) error {
	return c.do(ctx, http.MethodPost, "/pair", nil)
}

// Unpair deletes the worker from the cloud and leaves it dormant. When the
// cloud cannot be reached the worker stays paired and the error says why.
func (c *Client) Unpair(ctx context.Context) error {
	return c.do(ctx, http.MethodPost, "/unpair", nil)
}

// do sends method path and decodes a 2xx answer into out (nil skips it).
func (c *Client) do(ctx context.Context, method, path string, out any) error {
	request, err := http.NewRequestWithContext(ctx, method, "http://worker-admin"+path, nil)
	if err != nil {
		return fmt.Errorf("admin %s: %w", path, err)
	}

	response, err := c.http.Do(request)
	if err != nil {
		return fmt.Errorf("admin %s: %w", path, err)
	}
	defer response.Body.Close()

	if response.StatusCode >= 200 && response.StatusCode < 300 {
		if out == nil {
			return nil
		}

		if err := json.NewDecoder(response.Body).Decode(out); err != nil {
			return fmt.Errorf("decode admin %s: %w", path, err)
		}

		return nil
	}

	var body errorBody

	// A body that is not the expected JSON leaves it empty; the status then
	// names the failure.
	_ = json.NewDecoder(io.LimitReader(response.Body, maxBody)).Decode(&body)

	switch {
	case body.Error == codeDormant:
		return ErrDormant
	case body.Error == codeNotPairing:
		return ErrNotPairing
	case body.Message != "":
		return fmt.Errorf("admin %s: %s", path, body.Message)
	default:
		return fmt.Errorf("admin %s: unexpected status %d", path, response.StatusCode)
	}
}
