//go:build windows

package admin

import (
	"context"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	// pipeName is the admin channel on Windows, whatever the state directory.
	pipeName = `\\.\pipe\watchools-worker`

	// serviceName is the Windows service whose virtual account
	// (NT SERVICE\WatchoolsWorker) runs the worker.
	serviceName = "WatchoolsWorker"

	pipeBuffer = 64 << 10

	// busyRetry is how long a dial waits before trying a busy pipe again.
	busyRetry = 50 * time.Millisecond
)

// DefaultListenPath is the admin pipe; the state directory does not move it.
func DefaultListenPath(string) string {
	return pipeName
}

// DefaultPaths are the pipes a CLI tries, in order: flagPath when set, then
// the service's pipe.
func DefaultPaths(flagPath string) []string {
	if flagPath == "" || flagPath == pipeName {
		return []string{pipeName}
	}

	return []string{flagPath, pipeName}
}

// Listen creates the admin pipe at path. Its DACL grants SYSTEM, the
// Administrators group and the worker service's SID and nobody else, and the
// pipe refuses remote clients. A pipe another process already created is an
// error, so nothing can squat the name before the worker.
func Listen(path string) (net.Listener, error) {
	descriptor, err := windows.SecurityDescriptorFromString(pipeSDDL())
	if err != nil {
		return nil, fmt.Errorf("admin pipe: security descriptor: %w", err)
	}

	event, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return nil, fmt.Errorf("admin pipe: %w", err)
	}

	listener := &pipeListener{
		path: path,
		attributes: &windows.SecurityAttributes{
			Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
			SecurityDescriptor: descriptor,
		},
		overlapped: &windows.Overlapped{HEvent: event},
		next:       windows.InvalidHandle,
	}

	listener.next, err = listener.create(true)
	if err != nil {
		_ = windows.CloseHandle(event)

		return nil, fmt.Errorf("admin pipe: %w", err)
	}

	return listener, nil
}

// pipeSDDL is the pipe's DACL: generic all for SYSTEM, Administrators and
// the service SID, protected from inheritance.
func pipeSDDL() string {
	return "D:P(A;;GA;;;SY)(A;;GA;;;BA)(A;;GA;;;" + serviceSID(serviceName) + ")"
}

// serviceSID is the SID Windows gives NT SERVICE\<name>: S-1-5-80 followed
// by the SHA-1 of the upper-cased UTF-16LE name as five little-endian words.
// It is derived rather than looked up, so the pipe is guarded before the
// service is installed.
func serviceSID(name string) string {
	units := utf16.Encode([]rune(strings.ToUpper(name)))
	raw := make([]byte, 0, len(units)*2)

	for _, unit := range units {
		raw = binary.LittleEndian.AppendUint16(raw, unit)
	}

	sum := sha1.Sum(raw)

	var sid strings.Builder
	sid.WriteString("S-1-5-80")

	for i := range 5 {
		fmt.Fprintf(&sid, "-%d", binary.LittleEndian.Uint32(sum[i*4:]))
	}

	return sid.String()
}

// pipeListener serves a named pipe as a net.Listener: one pipe instance
// waits for the next client, and each connected instance becomes a Conn.
// Accept runs on one goroutine at a time, as http.Server calls it.
type pipeListener struct {
	path       string
	attributes *windows.SecurityAttributes
	// overlapped lives on the heap for the listener's life, so the kernel's
	// pointer to it stays valid while ConnectNamedPipe is pending.
	overlapped *windows.Overlapped

	mu        sync.Mutex
	next      windows.Handle
	accepting bool
	closed    bool
}

func (l *pipeListener) create(first bool) (windows.Handle, error) {
	name, err := windows.UTF16PtrFromString(l.path)
	if err != nil {
		return windows.InvalidHandle, err
	}

	flags := uint32(windows.PIPE_ACCESS_DUPLEX | windows.FILE_FLAG_OVERLAPPED)
	if first {
		flags |= windows.FILE_FLAG_FIRST_PIPE_INSTANCE
	}

	return windows.CreateNamedPipe(
		name,
		flags,
		windows.PIPE_TYPE_BYTE|windows.PIPE_READMODE_BYTE|windows.PIPE_WAIT|windows.PIPE_REJECT_REMOTE_CLIENTS,
		windows.PIPE_UNLIMITED_INSTANCES,
		pipeBuffer,
		pipeBuffer,
		0,
		l.attributes,
	)
}

// Accept waits for a client on the waiting instance, makes a new waiting
// instance and returns the connected one.
func (l *pipeListener) Accept() (net.Conn, error) {
	// 1. Take the waiting instance, making one when the last make failed.
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()

		return nil, net.ErrClosed
	}

	if l.next == windows.InvalidHandle {
		next, err := l.create(false)
		if err != nil {
			l.mu.Unlock()

			return nil, fmt.Errorf("admin pipe: %w", err)
		}

		l.next = next
	}

	handle := l.next
	l.accepting = true
	l.mu.Unlock()

	// 2. Wait for a client; Close cancels the wait.
	err := l.connect(handle)

	l.mu.Lock()
	defer l.mu.Unlock()

	l.accepting = false

	if l.closed {
		_ = windows.CloseHandle(handle)
		_ = windows.CloseHandle(l.overlapped.HEvent)
		l.next = windows.InvalidHandle

		return nil, net.ErrClosed
	}

	if err != nil {
		_ = windows.CloseHandle(handle)
		l.next = windows.InvalidHandle

		return nil, fmt.Errorf("admin pipe: %w", err)
	}

	// 3. The next client finds a fresh instance; a failure here is retried by
	// the next Accept.
	l.next, err = l.create(false)
	if err != nil {
		l.next = windows.InvalidHandle
	}

	return newPipeConn(handle, l.path), nil
}

// connect waits for a client on handle. A client that connected between
// CreateNamedPipe and the wait is ERROR_PIPE_CONNECTED, a success; one that
// came and went is ERROR_NO_DATA, and the instance waits again.
func (l *pipeListener) connect(handle windows.Handle) error {
	for {
		if err := windows.ResetEvent(l.overlapped.HEvent); err != nil {
			return err
		}

		err := windows.ConnectNamedPipe(handle, l.overlapped)
		if errors.Is(err, windows.ERROR_IO_PENDING) {
			var transferred uint32
			err = windows.GetOverlappedResult(handle, l.overlapped, &transferred, true)
		}

		switch {
		case err == nil, errors.Is(err, windows.ERROR_PIPE_CONNECTED):
			return nil
		case errors.Is(err, windows.ERROR_NO_DATA):
			if err := windows.DisconnectNamedPipe(handle); err != nil {
				return err
			}
		default:
			return err
		}
	}
}

// Close stops accepting. A pending Accept is cancelled and closes its own
// instance; connections already accepted are left to their owners.
func (l *pipeListener) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.closed {
		return nil
	}

	l.closed = true

	if l.accepting {
		_ = windows.CancelIoEx(l.next, nil)

		return nil
	}

	if l.next != windows.InvalidHandle {
		_ = windows.CloseHandle(l.next)
		l.next = windows.InvalidHandle
	}

	_ = windows.CloseHandle(l.overlapped.HEvent)

	return nil
}

func (l *pipeListener) Addr() net.Addr {
	return pipeAddr(l.path)
}

// pipeAddr is a pipe name as a net.Addr.
type pipeAddr string

func (a pipeAddr) Network() string {
	return "pipe"
}

func (a pipeAddr) String() string {
	return string(a)
}

// pipeConn is one connected pipe instance. os.NewFile ties the overlapped
// handle to the runtime's I/O completion port, which gives Read and Write
// without a blocked thread and the deadlines http.Server sets.
type pipeConn struct {
	*os.File

	addr pipeAddr
}

func newPipeConn(handle windows.Handle, path string) *pipeConn {
	return &pipeConn{
		File: os.NewFile(uintptr(handle), path),
		addr: pipeAddr(path),
	}
}

func (c *pipeConn) LocalAddr() net.Addr {
	return c.addr
}

func (c *pipeConn) RemoteAddr() net.Addr {
	return c.addr
}

// dialPath opens the pipe at path, waiting while every instance is busy. A
// failure is an *os.PathError, so errors.Is finds fs.ErrPermission for an
// access denied and fs.ErrNotExist for no pipe. The identification-only
// quality of service keeps a server squatting the name from impersonating
// the caller.
func dialPath(ctx context.Context, path string) (net.Conn, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}

	for {
		handle, err := windows.CreateFile(
			name,
			windows.GENERIC_READ|windows.GENERIC_WRITE,
			0,
			nil,
			windows.OPEN_EXISTING,
			windows.FILE_FLAG_OVERLAPPED|windows.SECURITY_SQOS_PRESENT|windows.SECURITY_IDENTIFICATION,
			0,
		)
		if err == nil {
			return newPipeConn(handle, path), nil
		}

		if !errors.Is(err, windows.ERROR_PIPE_BUSY) {
			return nil, &os.PathError{Op: "open", Path: path, Err: err}
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(busyRetry):
		}
	}
}
