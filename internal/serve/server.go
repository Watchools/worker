// Package serve is the worker's LAN server: it turns a cloud-signed grant
// into a session and streams the granted file's bytes to the app.
package serve

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/unicode"
	"golang.org/x/text/transform"

	"github.com/watchools/worker/internal/grant"
	"github.com/watchools/worker/internal/scan"
	"github.com/watchools/worker/internal/version"
)

// maxSessionBody bounds POST /v1/sessions; a grant is a few hundred bytes.
const maxSessionBody = 16 << 10

// maxSubtitleBytes bounds the sidecar a subtitle request reads into memory
// to convert it. Text subtitles run to a few MB; an ASS file with embedded
// fonts can be larger, and a bigger file is refused rather than buffered.
const maxSubtitleBytes = 32 << 20

// grantErrors maps each typed grant failure to the {error} code of its 401.
var grantErrors = []struct {
	err  error
	code string
}{
	{grant.ErrSignature, "bad_signature"},
	{grant.ErrUnknownKey, "unknown_key"},
	{grant.ErrWorker, "wrong_worker"},
	{grant.ErrExpired, "expired"},
	{grant.ErrReplay, "replayed"},
	{grant.ErrMalformed, "malformed_grant"},
}

// errNotServable covers every reason an indexed entry cannot be opened as
// the file that was scanned; the client sees a 404 either way.
var errNotServable = errors.New("entry is not servable")

// errSessionEnded is what a stream's Read returns once its session was
// revoked or expired.
var errSessionEnded = errors.New("session ended")

// Config wires a Server.
type Config struct {
	WorkerID string
	// Index is the worker's own scan; the server opens nothing else.
	Index    *scan.Index
	Verifier *grant.Verifier
	// Now is the clock for session lifetimes and expires_at. The runner
	// passes the cloud-offset clock it gives the Verifier, so expires_at
	// reads on the cloud's time. Nil means time.Now.
	Now func() time.Time
	// RemoteHost returns the public host (host or host:port) the worker is
	// reachable on through a tunnel or the owner's reverse proxy, empty when
	// there is none. It is read per session request, so it must be safe for
	// concurrent use. Nil means none.
	RemoteHost func() string
}

// Server is the LAN http.Handler:
//
//	GET  /v1/ping                -> 200 {worker_id, protocol, version}
//	POST /v1/sessions {grant}    -> 201 {session_url, expires_at, subtitles}, https only through the
//	                                remote host; 401 {error} for a grant
//	                                that fails verification; 404 {error} for an unindexed folder and path_hash
//	GET|HEAD /v1/s/{token}/stream -> the file through http.ServeContent; 404 {error} otherwise
//	GET|HEAD /v1/s/{token}/subs/{n} -> the n-th sidecar of the session's video as UTF-8 text;
//	                                404 {error} otherwise
//
// Every response, errors and 416 included, carries Cache-Control: no-store.
// The server writes no log line, so neither a grant nor a token can leak
// into one. It is safe for concurrent use.
type Server struct {
	workerID   string
	index      *scan.Index
	verifier   *grant.Verifier
	now        func() time.Time
	remoteHost func() string
	sessions   *sessions
	mux        *http.ServeMux
}

// New builds the Server for config.
func New(config Config) *Server {
	now := config.Now
	if now == nil {
		now = time.Now
	}

	s := &Server{
		workerID:   config.WorkerID,
		index:      config.Index,
		verifier:   config.Verifier,
		now:        now,
		remoteHost: config.RemoteHost,
		sessions:   newSessions(),
		mux:        http.NewServeMux(),
	}

	s.mux.HandleFunc("GET /v1/ping", s.ping)
	s.mux.HandleFunc("POST /v1/sessions", s.openSession)
	s.mux.HandleFunc("GET /v1/s/{token}/stream", s.stream)
	s.mux.HandleFunc("GET /v1/s/{token}/subs/{n}", s.subtitle)

	return s
}

// ServeHTTP routes r with the no-store guarantee applied to every answer,
// the mux's own 404 and 405 included.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(&noStoreWriter{ResponseWriter: w}, r)
}

// RevokeAll ends every session (the cloud's revoke command without a jti).
func (s *Server) RevokeAll() {
	s.sessions.revokeAll()
}

// RevokeJTI ends the sessions opened with the grant jti.
func (s *Server) RevokeJTI(jti string) {
	s.sessions.revokeJTI(jti)
}

func (s *Server) ping(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"worker_id": s.workerID,
		"protocol":  version.Protocol,
		"version":   version.Version,
	})
}

func (s *Server) openSession(w http.ResponseWriter, r *http.Request) {
	// 1. Read a bounded body holding exactly one {grant} object.
	raw, status, code := readGrant(w, r)
	if code != "" {
		writeError(w, status, code)

		return
	}

	// 2. Verify; this spends the jti, so a replay of the same grant is a 401.
	claims, err := s.verifier.Verify(raw)
	if err != nil {
		writeError(w, http.StatusUnauthorized, grantErrorCode(err))

		return
	}

	// 3. The grant may only name a file this worker indexed itself.
	entry, ok := s.index.Lookup(claims.Folder, claims.PathHash)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found")

		return
	}

	// 4. Open the session; the token is the only credential for the stream
	// and its subtitles, which share the session URL's origin.
	now := s.now()
	expires := now.Add(sessionLifetime(entry.Duration)).Truncate(time.Second)
	token := s.sessions.open(session{
		folderID:  claims.Folder,
		pathHash:  claims.PathHash,
		jti:       claims.JTI,
		expires:   expires,
		subtitles: entry.Subtitles,
	}, now)
	base := s.sessionBase(r) + "/v1/s/" + token

	writeJSON(w, http.StatusCreated, sessionAnswer{
		SessionURL: base + "/stream",
		ExpiresAt:  expires.UTC().Format(time.RFC3339),
		Subtitles:  subtitleAnswers(base, entry.Subtitles),
	})
}

// sessionAnswer is the 201 body of POST /v1/sessions.
type sessionAnswer struct {
	SessionURL string           `json:"session_url"`
	ExpiresAt  string           `json:"expires_at"`
	Subtitles  []subtitleAnswer `json:"subtitles"`
}

// subtitleAnswer lists one sidecar by URL only: its file name never leaves
// the worker.
type subtitleAnswer struct {
	URL string `json:"url"`
	// Language is null when the file name carries none.
	Language *string `json:"language"`
	Title    string  `json:"title"`
}

// subtitleAnswers lists sidecars as <base>/subs/<n>, n being the position
// the subtitle route resolves; an entry without sidecars gives [].
func subtitleAnswers(base string, sidecars []scan.Sidecar) []subtitleAnswer {
	answers := make([]subtitleAnswer, 0, len(sidecars))

	for n, sidecar := range sidecars {
		answer := subtitleAnswer{
			URL:   base + "/subs/" + strconv.Itoa(n),
			Title: sidecar.Title,
		}

		if sidecar.Language != "" {
			answer.Language = &sidecar.Language
		}

		answers = append(answers, answer)
	}

	return answers
}

// sessionBase is the origin a session URL is built on: https://<remote host>
// when the request's Host names the remote host (ports aside, any case),
// else http://<request Host>. The scheme never comes from a request header:
// a forwarding header is set by whoever sends the request.
func (s *Server) sessionBase(r *http.Request) string {
	if s.remoteHost != nil {
		if remote := s.remoteHost(); remote != "" && strings.EqualFold(hostname(r.Host), hostname(remote)) {
			return "https://" + remote
		}
	}

	return "http://" + r.Host
}

// hostname is host without its port.
func hostname(host string) string {
	if name, _, err := net.SplitHostPort(host); err == nil {
		return name
	}

	return host
}

// readGrant returns the grant text, or the status and error code to answer.
func readGrant(w http.ResponseWriter, r *http.Request) (string, int, string) {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSessionBody))

	var body struct {
		Grant string `json:"grant"`
	}

	if err := decoder.Decode(&body); err != nil {
		if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
			return "", http.StatusRequestEntityTooLarge, "request_too_large"
		}

		return "", http.StatusBadRequest, "invalid_request"
	}

	if decoder.Decode(&struct{}{}) != io.EOF || body.Grant == "" {
		return "", http.StatusBadRequest, "invalid_request"
	}

	return body.Grant, 0, ""
}

func grantErrorCode(err error) string {
	for _, known := range grantErrors {
		if errors.Is(err, known.err) {
			return known.code
		}
	}

	return "invalid_grant"
}

func (s *Server) stream(w http.ResponseWriter, r *http.Request) {
	// 1. The token names a live session; the session names a folder and a
	// path_hash.
	found, ok := s.sessions.find(r.PathValue("token"), s.now())
	if !ok {
		writeError(w, http.StatusNotFound, "not_found")

		return
	}

	// 2. Resolve them through the current index, never the request.
	entry, ok := s.index.Lookup(found.folderID, found.pathHash)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found")

		return
	}

	// 3. Open it confined to its folder root.
	file, info, err := openEntry(entry)
	if err != nil {
		writeError(w, http.StatusNotFound, "not_found")

		return
	}
	defer file.Close()

	// 4. Explicit type and strong validator, then ranges, HEAD and
	// conditionals are ServeContent's. The reader re-checks the session on
	// every Read, so a revoke ends a stream already under way.
	token := r.PathValue("token")
	live := &liveReader{
		file: file,
		alive: func() bool {
			_, ok := s.sessions.find(token, s.now())

			return ok
		},
	}

	w.Header().Set("Content-Type", scan.ContentType(entry.RawRel))
	w.Header().Set("ETag", fmt.Sprintf(`"%x-%x"`, info.Size(), info.ModTime().UnixNano()))
	http.ServeContent(w, r, "", info.ModTime(), live)
}

// liveReader is the ReadSeeker ServeContent copies from. Seek is the file's,
// so range serving is untouched; Read fails once alive reports false, which
// aborts the response mid-body and the client sees a short read.
type liveReader struct {
	file  io.ReadSeeker
	alive func() bool
}

func (l *liveReader) Read(p []byte) (int, error) {
	if !l.alive() {
		return 0, errSessionEnded
	}

	return l.file.Read(p)
}

func (l *liveReader) Seek(offset int64, whence int) (int64, error) {
	return l.file.Seek(offset, whence)
}

// subtitle serves the n-th sidecar of a live session's video as UTF-8 text.
func (s *Server) subtitle(w http.ResponseWriter, r *http.Request) {
	// 1. The token names a live session whose video is still indexed, exactly
	// as for the stream; the entry gives the folder root.
	found, ok := s.sessions.find(r.PathValue("token"), s.now())
	if !ok {
		writeError(w, http.StatusNotFound, "not_found")

		return
	}

	entry, ok := s.index.Lookup(found.folderID, found.pathHash)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found")

		return
	}

	// 2. n picks a sidecar from the list the session answer gave, not the
	// current index, so a rescan cannot shift a listed position; the request
	// never names a path.
	sidecar, ok := sidecarAt(found.subtitles, r.PathValue("n"))
	if !ok {
		writeError(w, http.StatusNotFound, "not_found")

		return
	}

	// 3. Open it confined to the folder root and convert it to UTF-8.
	body, info, err := readSidecar(entry, sidecar)
	if err != nil {
		writeError(w, http.StatusNotFound, "not_found")

		return
	}

	w.Header().Set("Content-Type", scan.SubtitleContentType(sidecar.RawRel))
	http.ServeContent(w, r, "", info.ModTime(), bytes.NewReader(body))
}

// sidecarAt returns sidecars[n] for n in canonical decimal form only, so
// "01" and "+1" are not other names for the same subtitle.
func sidecarAt(sidecars []scan.Sidecar, raw string) (scan.Sidecar, bool) {
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 || n >= len(sidecars) || strconv.Itoa(n) != raw {
		return scan.Sidecar{}, false
	}

	return sidecars[n], true
}

// readSidecar reads a sidecar below the entry's root as UTF-8. A file that
// is not valid UTF-8 is decoded as UTF-16 when it starts with a UTF-16 byte
// order mark, else as Windows-1254, the usual legacy encoding of Turkish
// subtitles; mpv would otherwise show it broken.
func readSidecar(entry scan.Entry, sidecar scan.Sidecar) ([]byte, fs.FileInfo, error) {
	if !scan.IsSubtitle(sidecar.RawRel) {
		return nil, nil, errNotServable
	}

	file, info, err := openInRoot(entry.FolderID, entry.Root, sidecar.RawRel)
	if err != nil {
		return nil, nil, err
	}
	defer file.Close()

	if info.Size() > maxSubtitleBytes {
		return nil, nil, errNotServable
	}

	raw, err := io.ReadAll(io.LimitReader(file, maxSubtitleBytes))
	if err != nil {
		return nil, nil, fmt.Errorf("read in folder %s: %w", entry.FolderID, err)
	}

	if utf8.Valid(raw) {
		return raw, info, nil
	}

	decoded, _, err := transform.Bytes(unicode.BOMOverride(charmap.Windows1254.NewDecoder()), raw)
	if err != nil {
		return nil, nil, fmt.Errorf("decode in folder %s: %w", entry.FolderID, err)
	}

	return decoded, info, nil
}

// openEntry opens entry.RawRel below entry.Root as the regular video file
// the scanner indexed.
func openEntry(entry scan.Entry) (*os.File, fs.FileInfo, error) {
	if !scan.IsVideo(entry.RawRel) {
		return nil, nil, errNotServable
	}

	return openInRoot(entry.FolderID, entry.Root, entry.RawRel)
}

// openInRoot opens rawRel below rootPath as a regular file. os.Root refuses
// .. and symlinks that leave the root; the Lstat and SameFile checks also
// refuse a symlink inside it, and a file swapped between the two calls,
// because the scanner never indexes links. folderID only labels errors.
func openInRoot(folderID, rootPath, rawRel string) (*os.File, fs.FileInfo, error) {
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, nil, fmt.Errorf("open folder %s: %w", folderID, err)
	}
	defer root.Close()

	name := filepath.FromSlash(rawRel)

	linked, err := root.Lstat(name)
	if err != nil {
		return nil, nil, fmt.Errorf("lstat in folder %s: %w", folderID, err)
	}

	// Refuse before Open: opening a FIFO or device would block or misbehave.
	if !linked.Mode().IsRegular() {
		return nil, nil, errNotServable
	}

	file, err := root.Open(name)
	if err != nil {
		return nil, nil, fmt.Errorf("open in folder %s: %w", folderID, err)
	}

	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(linked, info) {
		_ = file.Close()

		return nil, nil, errNotServable
	}

	return file, info, nil
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, map[string]string{"error": code})
}

// noStoreWriter sets Cache-Control: no-store as the header goes out, which
// is the only point that covers every path: http.ServeContent deletes the
// header on its own error answers (416 among them) since Go 1.23.
type noStoreWriter struct {
	http.ResponseWriter
	wroteHeader bool
}

func (w *noStoreWriter) WriteHeader(status int) {
	w.Header().Set("Cache-Control", "no-store")

	if status >= http.StatusOK {
		w.wroteHeader = true
	}

	w.ResponseWriter.WriteHeader(status)
}

func (w *noStoreWriter) Write(body []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}

	return w.ResponseWriter.Write(body)
}

// ReadFrom keeps the underlying writer's sendfile path for ServeContent's
// copy, which a plain wrapper would hide.
func (w *noStoreWriter) ReadFrom(src io.Reader) (int64, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}

	return io.Copy(w.ResponseWriter, src)
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w *noStoreWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}
