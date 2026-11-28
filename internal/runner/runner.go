// Package runner is the worker's main loop: it pairs with the cloud, serves
// the indexed folders on the LAN and applies the commands each poll brings.
package runner

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/watchools/worker/internal/capability"
	"github.com/watchools/worker/internal/cloud"
	"github.com/watchools/worker/internal/grant"
	"github.com/watchools/worker/internal/scan"
	"github.com/watchools/worker/internal/serve"
	"github.com/watchools/worker/internal/state"
	"github.com/watchools/worker/internal/tunnel"
)

// Command types of protocol 1.
const (
	commandSetFolders = "set_folders"
	commandScan       = "scan"
	commandRevoke     = "revoke"
)

const (
	cloudTimeout      = 60 * time.Second
	readHeaderTimeout = 10 * time.Second
	shutdownTimeout   = 5 * time.Second
	maxBackoff        = 60 * time.Second
	maxDetailRunes    = 200
)

// Config wires a Runner.
type Config struct {
	// CloudURL is the API base, e.g. https://api.watchools.com/api/v1.
	CloudURL string
	// Roots are the directories a set_folders path must live under.
	Roots    []string
	StateDir string
	// Listen is the LAN listen address, e.g. :8737.
	Listen string
	// Advertise, when set, is the one host:port reported to the cloud.
	Advertise string
	// Cloudflared is the cloudflared executable a tunnel runs: a path, or a
	// name looked up on PATH.
	Cloudflared string
	// TunnelToken is the owner's own Cloudflare Tunnel token, run while the
	// cloud provisions none; it needs RemoteHost. It reaches cloudflared
	// through the environment only.
	TunnelToken string
	// RemoteHost (host or host:port) is the owner's public https name for the
	// worker: the hostname of TunnelToken's tunnel, or, without a token, the
	// owner's own reverse proxy, which needs no cloudflared.
	RemoteHost string
	// Name is how the worker presents itself when pairing.
	Name string
	// RescanInterval is how long after the last timed rescan ended every
	// folder is rescanned without a scan command, uploading only the folders
	// whose files changed; 0 turns the timed rescan off.
	RescanInterval time.Duration
	Prober         scan.Prober
	Logger         *log.Logger

	// Wait sleeps d or until ctx ends, returning ctx's error then. Nil
	// sleeps for real; tests record the cadence instead of living it.
	Wait func(ctx context.Context, d time.Duration) error
	// Probe measures the machine once at start. Nil is capability.Probe.
	Probe func(ctx context.Context) capability.Capability
}

// Runner owns the worker's state. Every method runs on the goroutine that
// called Run or Pair, except the timed rescan, which runs on its own
// goroutine under scanMu while the poll loop goes on; the LAN server
// goroutines only read the cloud keys and the clock offset, through trust,
// and the pairing phase, through status.
type Runner struct {
	config Config
	log    *log.Logger
	wait   func(ctx context.Context, d time.Duration) error
	client *cloud.Client
	state  *state.State
	trust  *trust
	lan    *lanHandler
	// status is the pairing phase the LAN status page and /v1/pairing show.
	status *pairingStatus

	// index and server belong to the current pairing; activate replaces
	// both, never while a timed rescan runs.
	index  *scan.Index
	server *serve.Server

	// scanMu runs one scan at a time. It guards scans, unsent and every
	// write to state.Folders, which the timed rescan reads. scans holds each
	// folder's last scan, whose probe facts the next scan reuses for
	// unchanged files; unsent holds the folders whose last upload failed.
	scanMu sync.Mutex
	scans  map[string][]scan.Item
	unsent map[string]bool

	port       int
	capability capability.Capability

	// tunnel runs cloudflared for the current remote source. remoteHost is
	// that source's public host ("" for none), read by the LAN server
	// goroutines; viaTunnel says it is reachable only while tunnel is ready.
	tunnel     *tunnel.Supervisor
	remoteHost atomic.Pointer[string]
	viaTunnel  bool
	// remoteOff is the cloud's remote_access false, kept until a poll says
	// true; it overrides every remote source.
	remoteOff bool

	// treeHash is the hash of the tree this pairing last uploaded, written
	// by the one tree goroutine; treeOff turns uploads off for the process
	// once the cloud lacks the route; treeWalking is set while a walk, even
	// an abandoned one, has not returned.
	treeHash    [sha256.Size]byte
	treeOff     atomic.Bool
	treeWalking atomic.Bool
}

// New builds a Runner for config.
func New(config Config) *Runner {
	status := newPairingStatus()
	r := &Runner{
		config: config,
		log:    config.Logger,
		wait:   config.Wait,
		trust:  &trust{},
		status: status,
		lan: &lanHandler{
			status: status,
			local:  newLocalRule(config),
			name:   config.Name,
			roots:  config.Roots,
		},
	}

	if r.wait == nil {
		r.wait = sleep
	}

	r.client = &cloud.Client{
		BaseURL: config.CloudURL,
		HTTP: &http.Client{
			Timeout: cloudTimeout,
		},
		Token: func() string {
			return r.state.Token
		},
	}

	r.tunnel = tunnel.New(tunnel.Config{
		Binary: config.Cloudflared,
		Logger: config.Logger,
		Wait:   r.wait,
	})

	return r
}

// Pair pairs the worker and saves the token, without serving. A worker that
// is already paired is left as it is. It returns nil when ctx ends.
func (r *Runner) Pair(ctx context.Context) error {
	if err := r.load(); err != nil {
		return err
	}

	if r.state.Token != "" {
		r.log.Printf(
			"Already paired as worker %s; delete %s to pair again.",
			r.state.WorkerID,
			filepath.Join(r.config.StateDir, state.FileName),
		)

		return nil
	}

	return quiet(ctx, r.pair(ctx))
}

// Run pairs when the state holds no token, serves the LAN and polls until
// ctx ends, which is a clean nil. A 401 from the cloud wipes the pairing and
// pairs again. It returns an error for what retrying cannot fix: a protocol
// the cloud refuses (a *cloud.ProtocolError), a denied pairing, a port in
// use, an unwritable state directory.
func (r *Runner) Run(ctx context.Context) error {
	// 1. Load the state; the flags are the owner's word on the roots.
	if err := r.load(); err != nil {
		return err
	}

	r.state.Roots = r.config.Roots
	if err := r.state.Save(); err != nil {
		return err
	}

	// 2. Bind the LAN port before pairing, so a port in use fails the start
	// rather than the minute after the owner approved the code.
	stopServing, err := r.serveLAN()
	if err != nil {
		return err
	}
	defer stopServing()
	defer r.tunnel.Stop()

	// 3. The capability is a property of the machine: measure it once.
	probe := r.config.Probe
	if probe == nil {
		probe = capability.Probe
	}

	r.capability = probe(ctx)

	// 4. Pair, then poll until the cloud forgets the worker or ctx ends.
	for {
		if r.state.Token == "" {
			if err := r.pair(ctx); err != nil {
				return quiet(ctx, err)
			}
		}

		r.activate()

		err := r.poll(ctx)
		if ctx.Err() == nil && errors.Is(err, cloud.ErrUnpaired) {
			if err := r.unpair(); err != nil {
				return err
			}

			continue
		}

		return quiet(ctx, err)
	}
}

func (r *Runner) load() error {
	loaded, err := state.Load(r.config.StateDir)
	if err != nil {
		return err
	}

	r.state = loaded

	return nil
}

// serveLAN binds the listen address and serves r.lan on it. The returned
// func shuts the server down, cutting streams that outlive the timeout.
func (r *Runner) serveLAN() (func(), error) {
	listener, err := net.Listen("tcp", r.config.Listen)
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", r.config.Listen, err)
	}

	r.port = listener.Addr().(*net.TCPAddr).Port
	server := &http.Server{
		Handler:           r.lan,
		ReadHeaderTimeout: readHeaderTimeout,
	}

	go func() {
		if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			r.log.Printf("LAN server stopped: %v", err)
		}
	}()

	r.log.Printf("Serving the LAN on %s", listener.Addr())

	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()

		if err := server.Shutdown(ctx); err != nil {
			_ = server.Close()
		}
	}, nil
}

// pair runs the device-code flow until the owner approves, then saves the
// pairing. An expired code is replaced by a new one; the cloud being
// unreachable is retried with backoff. Only the user code is logged. The
// pair/start carries the LAN URLs when the LAN is served, so the app on the
// same network can offer the worker without a typed code.
func (r *Runner) pair(ctx context.Context) error {
	failures := 0

	for {
		r.status.connecting()

		var lan []string
		if r.port != 0 {
			lan = lanPairingURLs(lanEndpoints(r.config.Advertise, r.port))
		}

		start, err := r.client.PairStart(ctx, r.config.Name, lan)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, cloud.ErrProtocol) {
				return err
			}

			failures++
			if err := r.backoff(ctx, failures, "pairing", err); err != nil {
				return err
			}

			continue
		}

		failures = 0
		r.status.pairing(start.UserCode)

		r.log.Printf("Pair code: %s", start.UserCode)
		r.log.Print("Approve it in the Watchools app under Settings > Workers.")

		pairing, err := r.client.AwaitToken(ctx, start, r.wait)
		switch {
		case errors.Is(err, cloud.ErrExpiredToken):
			r.log.Print("The pair code expired; requesting a new one.")

			continue
		case err != nil:
			return fmt.Errorf("pairing: %w", err)
		}

		return r.savePairing(pairing)
	}
}

// savePairing stores the token of the last successful exchange: each
// exchange rotates it, so an earlier one is already dead.
func (r *Runner) savePairing(pairing cloud.Pairing) error {
	r.state.WorkerID = pairing.WorkerID
	r.state.Token = pairing.Token
	r.state.CloudKeys = pairing.CloudKeys
	r.state.ClockOffset = pairing.ServerTime - time.Now().Unix()

	if err := r.state.Save(); err != nil {
		return err
	}

	r.log.Printf("Paired as worker %s.", pairing.WorkerID)

	return nil
}

// activate builds the LAN server of the current pairing with a new Index
// and a new Verifier, so no entry and no spent jti of an earlier pairing
// carries over, and swaps it in for the next request. The new pairing has
// not had the folder tree yet.
func (r *Runner) activate() {
	r.trust.set(r.state.CloudKeys, r.state.ClockOffset)
	r.index = scan.NewIndex()
	r.scans = map[string][]scan.Item{}
	r.unsent = map[string]bool{}
	r.treeHash = [sha256.Size]byte{}
	r.server = serve.New(serve.Config{
		WorkerID:   r.state.WorkerID,
		Index:      r.index,
		Verifier:   grant.NewVerifier(r.state.WorkerID, r.trust.cloudKeys, r.trust.now),
		Now:        r.trust.now,
		RemoteHost: r.currentRemoteHost,
	})
	r.lan.current.Store(r.server)
	r.status.paired()
}

// unpair forgets everything the cloud gave the worker: sessions, spent jtis
// (with the server), cloud keys, folders, the token and the tunnel, which
// stops. The roots stay.
func (r *Runner) unpair() error {
	r.log.Print("The cloud no longer knows this worker; pairing again.")

	r.lan.current.Store(nil)
	r.status.connecting()
	r.server.RevokeAll()
	r.trust.set(nil, 0)
	r.syncRemote("", "")

	return r.state.Wipe()
}

// pickRemote chooses the remote source: none while the cloud has remote
// access off, else the tunnel the cloud provisioned, else the owner's tunnel
// token with RemoteHost, else RemoteHost alone (the owner's reverse proxy,
// no cloudflared), else none.
func (r *Runner) pickRemote(provisioned *cloud.Tunnel) (token, host string) {
	if r.remoteOff {
		return "", ""
	}

	if provisioned != nil && provisioned.Token != "" && provisioned.Hostname != "" {
		return provisioned.Token, provisioned.Hostname
	}

	return r.config.TunnelToken, r.config.RemoteHost
}

// applyRemoteAccess takes a poll's remote_access. A cloud that sends no key
// changes nothing: one that predates the switch leaves remote access on, and
// a false stays until a poll says true.
func (r *Runner) applyRemoteAccess(allowed *bool) {
	if allowed != nil {
		r.remoteOff = !*allowed
	}
}

// syncRemote points cloudflared at token (an empty token stops it) and makes
// host the remote host the LAN server and the poll read.
func (r *Runner) syncRemote(token, host string) {
	r.tunnel.Set(token)
	r.viaTunnel = token != ""
	r.remoteHost.Store(&host)
}

// currentRemoteHost is the remote host for the LAN server goroutines.
func (r *Runner) currentRemoteHost() string {
	if host := r.remoteHost.Load(); host != nil {
		return *host
	}

	return ""
}

// poll restores the index from disk, then polls every poll_after and applies
// what each answer brings. It returns on ctx ending, cloud.ErrUnpaired or a
// refused protocol; other failures are retried with backoff. A timed rescan
// still running then is cancelled and waited for, so it never outlives the
// pairing it scanned for.
func (r *Runner) poll(ctx context.Context) error {
	// 1. The index lives in memory: rebuild it for folders assigned before a
	// restart, and tell the cloud what changed on disk meanwhile.
	if err := r.scanAll(ctx, scanCommanded); err != nil {
		if fatal(ctx, err) {
			return err
		}

		r.log.Printf("Startup scan: %v", err)
	}

	// 2. The owner's remote source applies until a poll brings the cloud's.
	r.syncRemote(r.pickRemote(nil))

	// 3. Poll, apply, start a rescan or a tree upload when due, wait. Both
	// run beside the loop: the cloud counts a worker offline after 30 s
	// without a poll, and a walk of a network share can take longer.
	// rescanDone and treeDone are nil while none runs. The next rescan is due
	// an interval after the last ended; the tree is due on activation and
	// after every scan.
	rescanCtx, cancelRescan := context.WithCancel(ctx)
	var rescanDone, treeDone chan struct{}

	defer func() {
		cancelRescan()

		if rescanDone != nil {
			<-rescanDone
		}

		if treeDone != nil {
			<-treeDone
		}
	}()

	failures := 0
	nextRescan := time.Now().Add(r.config.RescanInterval)
	treeDue := true

	for {
		response, err := r.client.Poll(ctx, cloud.PollRequest{
			Endpoints:  r.endpoints(),
			Capability: &r.capability,
			ListenPort: r.port,
		})
		if err != nil {
			if fatal(ctx, err) || errors.Is(err, cloud.ErrProtocol) {
				return err
			}

			failures++
			if err := r.backoff(ctx, failures, "poll", err); err != nil {
				return err
			}

			continue
		}

		failures = 0
		r.applyPoll(response)
		r.applyRemoteAccess(response.RemoteAccess)
		r.syncRemote(r.pickRemote(response.Tunnel))

		if err := r.runCommands(ctx, response.Commands); err != nil {
			return err
		}

		if slices.ContainsFunc(response.Commands, scans) {
			treeDue = true
		}

		if rescanDone != nil && closed(rescanDone) {
			rescanDone = nil
			nextRescan = time.Now().Add(r.config.RescanInterval)
			treeDue = true
		}

		if r.config.RescanInterval > 0 && rescanDone == nil && !time.Now().Before(nextRescan) {
			rescanDone = r.startRescan(rescanCtx)
		}

		if treeDone != nil && closed(treeDone) {
			treeDone = nil
		}

		if treeDue && treeDone == nil {
			treeDone = r.startTreeUpload(rescanCtx)
			treeDue = false
		}

		if err := r.wait(ctx, time.Duration(max(response.PollAfter, 1))*time.Second); err != nil {
			return err
		}
	}
}

// startRescan rescans every folder on its own goroutine and returns the
// channel it closes when done. A failure is logged: the next poll says
// whether the cloud still knows the worker.
func (r *Runner) startRescan(ctx context.Context) chan struct{} {
	done := make(chan struct{})

	go func() {
		defer close(done)

		if err := r.scanAll(ctx, scanTimed); err != nil && ctx.Err() == nil {
			r.log.Printf("Timed rescan: %v", err)
		}
	}()

	return done
}

// scans reports whether command makes the worker scan.
func scans(command cloud.Command) bool {
	return command.Type == commandSetFolders || command.Type == commandScan
}

// closed reports whether done is closed, without blocking.
func closed(done chan struct{}) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}

// applyPoll takes the keys and the clock of a poll answer. A failed save is
// logged, not fatal: memory already holds the new values and the next
// change saves again.
func (r *Runner) applyPoll(response cloud.PollResponse) {
	offset := response.ServerTime - time.Now().Unix()
	r.trust.set(response.CloudKeys, offset)

	if offset == r.state.ClockOffset && slices.Equal(response.CloudKeys, r.state.CloudKeys) {
		return
	}

	r.state.CloudKeys = response.CloudKeys
	r.state.ClockOffset = offset

	if err := r.state.Save(); err != nil {
		r.log.Printf("Saving the cloud keys: %v", err)
	}
}

// runCommands applies commands in order and acks each. A lost ack is
// logged: the cloud delivers a command once, so it is not retried.
func (r *Runner) runCommands(ctx context.Context, commands []cloud.Command) error {
	for _, command := range commands {
		status, detail, err := r.apply(ctx, command)
		if err != nil {
			return err
		}

		if err := r.client.Ack(ctx, command.ID, status, detail); err != nil {
			if fatal(ctx, err) {
				return err
			}

			r.log.Printf("Ack of command %s: %v", command.ID, err)
		}
	}

	return nil
}

// apply runs one command and returns its ack. The error is set only for
// what ends the poll loop (ctx, unpaired); every other failure is an ack.
func (r *Runner) apply(ctx context.Context, command cloud.Command) (cloud.AckStatus, string, error) {
	switch command.Type {
	case commandSetFolders:
		return r.setFolders(ctx, command.Payload)
	case commandScan:
		return r.scanCommand(ctx, command.Payload)
	case commandRevoke:
		return r.revoke(command.Payload)
	default:
		return cloud.AckUnsupported, shortDetail(fmt.Errorf("unknown command type %q", command.Type)), nil
	}
}

// setFolders replaces the folder list with the payload's folders that lie
// inside a root, stops serving the dropped ones and scans the kept ones. A
// refused path fails the ack but does not stop the valid folders.
func (r *Runner) setFolders(ctx context.Context, raw json.RawMessage) (cloud.AckStatus, string, error) {
	var payload struct {
		Folders []state.Folder `json:"folders"`
	}

	if err := decodePayload(raw, &payload); err != nil {
		return cloud.AckFailed, "invalid set_folders payload", nil
	}

	r.scanMu.Lock()
	defer r.scanMu.Unlock()

	// 1. Keep the resolved path, so a link changed later cannot move a folder.
	var kept []state.Folder
	var problems []error

	for _, folder := range payload.Folders {
		resolved, err := resolveInside(folder.Path, r.state.Roots)
		if err != nil {
			problems = append(problems, err)

			continue
		}

		kept = append(kept, state.Folder{ID: folder.ID, Path: resolved})
	}

	// 2. A dropped folder stops being servable at once.
	for _, folder := range r.state.Folders {
		if !slices.ContainsFunc(kept, func(k state.Folder) bool { return k.ID == folder.ID }) {
			r.forget(folder.ID)
		}
	}

	r.state.Folders = kept
	if err := r.state.Save(); err != nil {
		return cloud.AckFailed, "the worker could not save its state", nil
	}

	// 3. Index the kept folders.
	if err := r.scanFolders(ctx, kept, scanCommanded); err != nil {
		if fatal(ctx, err) {
			return "", "", err
		}

		problems = append(problems, err)
	}

	if len(problems) > 0 {
		return cloud.AckFailed, shortDetail(errors.Join(problems...)), nil
	}

	return cloud.AckDone, "", nil
}

// scanCommand rescans one folder, or every folder when folder_id is absent.
func (r *Runner) scanCommand(ctx context.Context, raw json.RawMessage) (cloud.AckStatus, string, error) {
	var payload struct {
		FolderID string `json:"folder_id"`
	}

	if err := decodePayload(raw, &payload); err != nil {
		return cloud.AckFailed, "invalid scan payload", nil
	}

	r.scanMu.Lock()
	defer r.scanMu.Unlock()

	folders := r.state.Folders
	if payload.FolderID != "" {
		index := slices.IndexFunc(folders, func(f state.Folder) bool { return f.ID == payload.FolderID })
		if index < 0 {
			return cloud.AckFailed, shortDetail(fmt.Errorf("unknown folder %s", payload.FolderID)), nil
		}

		folders = folders[index : index+1]
	}

	if err := r.scanFolders(ctx, folders, scanCommanded); err != nil {
		if fatal(ctx, err) {
			return "", "", err
		}

		return cloud.AckFailed, shortDetail(err), nil
	}

	return cloud.AckDone, "", nil
}

// revoke ends the sessions of one grant jti, or every session.
func (r *Runner) revoke(raw json.RawMessage) (cloud.AckStatus, string, error) {
	var payload struct {
		JTI string `json:"jti"`
	}

	if err := decodePayload(raw, &payload); err != nil {
		return cloud.AckFailed, "invalid revoke payload", nil
	}

	if payload.JTI == "" {
		r.server.RevokeAll()
	} else {
		r.server.RevokeJTI(payload.JTI)
	}

	return cloud.AckDone, "", nil
}

// scanMode says who asked for a scan, which decides what an empty result
// means.
type scanMode int

const (
	// scanCommanded trusts the disk: a folder found empty is emptied in the
	// index and in the cloud. The startup scan, set_folders and scan run so.
	scanCommanded scanMode = iota
	// scanTimed refuses to empty a folder the last scan found files in: an
	// unmounted share reads as an empty directory, and a timer must not wipe
	// the owner's library over it.
	scanTimed
)

// scanAll scans every assigned folder under scanMu.
func (r *Runner) scanAll(ctx context.Context, mode scanMode) error {
	r.scanMu.Lock()
	defer r.scanMu.Unlock()

	return r.scanFolders(ctx, r.state.Folders, mode)
}

// scanFolders scans each folder and joins the failures. It stops at the
// first fatal one (ctx, unpaired). The caller holds scanMu.
func (r *Runner) scanFolders(ctx context.Context, folders []state.Folder, mode scanMode) error {
	var problems []error

	for _, folder := range folders {
		if err := r.scanFolder(ctx, folder, mode); err != nil {
			if fatal(ctx, err) {
				return err
			}

			problems = append(problems, err)
		}
	}

	return errors.Join(problems...)
}

// scanFolder serves and uploads the complete current content of folder. A
// timed rescan that finds the cloud's rows unchanged serves the new scan (its
// sidecars may differ) and uploads nothing.
func (r *Runner) scanFolder(ctx context.Context, folder state.Folder, mode scanMode) error {
	// 1. Check the folder against the roots again: the disk can have changed
	// since set_folders, and the worker opens nothing outside a root.
	root, err := resolveInside(folder.Path, r.state.Roots)
	if err != nil {
		r.forget(folder.ID)

		return fmt.Errorf("folder %s: %w", folder.ID, err)
	}

	// 2. Scan, probing only the files that changed since the last scan.
	previous, scanned := r.scans[folder.ID]

	items, err := scan.Scan(ctx, folder.ID, root, r.config.Prober, previous)
	if err != nil {
		return err
	}

	if mode == scanTimed && len(items) == 0 && len(previous) > 0 {
		return fmt.Errorf(
			"folder %s: found no files where the last scan found %d; keeping them",
			folder.ID,
			len(previous),
		)
	}

	// 3. Serve exactly what is on disk now; Put replaces the folder's entries.
	r.index.Put(folder.ID, root, items)
	r.scans[folder.ID] = items

	// 4. A timer skips the upload when the cloud already holds these rows;
	// an owner's command always uploads.
	if mode == scanTimed && scanned && !r.unsent[folder.ID] && sameRows(previous, items) {
		return nil
	}

	// 5. Upload the same complete scan under one scan id.
	if err := r.client.UploadIndex(ctx, folder.ID, newUUID(), items); err != nil {
		r.unsent[folder.ID] = true

		return fmt.Errorf("upload folder %s: %w", folder.ID, err)
	}

	delete(r.unsent, folder.ID)

	return nil
}

// sameRows reports whether two scans of a folder upload the same rows: the
// same files with the same size and mtime, each with facts known in both or
// in neither, so a file probed after an earlier probe failed is uploaded.
func sameRows(previous, items []scan.Item) bool {
	return slices.EqualFunc(previous, items, func(a, b scan.Item) bool {
		return a.RawRel == b.RawRel && a.Size == b.Size && a.MTime == b.MTime && (a.Facts == nil) == (b.Facts == nil)
	})
}

// forget stops serving folderID and drops its last scan. The caller holds
// scanMu.
func (r *Runner) forget(folderID string) {
	r.index.Remove(folderID)
	delete(r.scans, folderID)
	delete(r.unsent, folderID)
}

// backoff logs a failed cloud call and waits 1, 2, 4 ... seconds, at most a
// minute. Client errors carry no token, so the error is safe to log.
func (r *Runner) backoff(ctx context.Context, failures int, what string, err error) error {
	delay := min(time.Second<<min(failures-1, 6), maxBackoff)
	r.log.Printf("The %s call failed: %v; retrying in %s.", what, err, delay)

	return r.wait(ctx, delay)
}

// fatal reports whether err ends the poll loop rather than one command.
func fatal(ctx context.Context, err error) bool {
	return ctx.Err() != nil || errors.Is(err, cloud.ErrUnpaired)
}

// quiet turns the error of a cancelled ctx into the clean stop it is.
func quiet(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return nil
	}

	return err
}

// decodePayload decodes a command payload; an absent one leaves v zero.
func decodePayload(raw json.RawMessage, v any) error {
	if len(raw) == 0 {
		return nil
	}

	return json.Unmarshal(raw, v)
}

// shortDetail is the ack detail for err: one line, at most 200 runes.
func shortDetail(err error) string {
	detail := []rune(strings.ReplaceAll(err.Error(), "\n", "; "))
	if len(detail) > maxDetailRunes {
		detail = detail[:maxDetailRunes]
	}

	return string(detail)
}

// newUUID returns a random version 4 UUID.
func newUUID() string {
	var raw [16]byte
	_, _ = rand.Read(raw[:])

	raw[6] = raw[6]&0x0f | 0x40
	raw[8] = raw[8]&0x3f | 0x80

	return fmt.Sprintf("%x-%x-%x-%x-%x", raw[0:4], raw[4:6], raw[6:8], raw[8:10], raw[10:16])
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

// trust is what the LAN server goroutines read of the pairing: the cloud
// keys and the clock offset. It is safe for concurrent use.
type trust struct {
	mu   sync.RWMutex
	keys []state.CloudKey
	// offset is cloud minus local time, in seconds.
	offset int64
}

func (t *trust) set(keys []state.CloudKey, offset int64) {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.keys = keys
	t.offset = offset
}

func (t *trust) cloudKeys() []state.CloudKey {
	t.mu.RLock()
	defer t.mu.RUnlock()

	return t.keys
}

// now is the cloud's clock, which grant iat and exp are stamped with.
func (t *trust) now() time.Time {
	t.mu.RLock()
	defer t.mu.RUnlock()

	return time.Now().Add(time.Duration(t.offset) * time.Second)
}

// lanHandler is the one handler the LAN listener ever has. The listener is
// bound once per process, and each pairing gets a fresh serve.Server (own
// Index, own Verifier and jti set, own sessions) stored here. The atomic
// swap is the whole synchronisation: a request runs on the server it loaded,
// and after unpair no new request reaches the old one, whose sessions are
// revoked. Rebuilding the server
// rather than mutating it keeps serve unaware of pairing.
//
// The status page and /v1/pairing are answered here in every state, before
// any server: they describe the pairing rather than belong to one.
type lanHandler struct {
	current atomic.Pointer[serve.Server]

	status *pairingStatus
	local  localRule
	name   string
	roots  []string
}

func (h *lanHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		switch r.URL.Path {
		case "/":
			h.serveStatusPage(w, r)

			return
		case "/v1/pairing":
			h.servePairing(w, r)

			return
		}
	}

	server := h.current.Load()
	if server == nil {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"not_paired"}` + "\n"))

		return
	}

	server.ServeHTTP(w, r)
}
