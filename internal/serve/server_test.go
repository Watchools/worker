package serve

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/watchools/worker/internal/grant"
	"github.com/watchools/worker/internal/scan"
	"github.com/watchools/worker/internal/state"
	"github.com/watchools/worker/internal/version"
)

const (
	workerID = "9d2f6c1e-4b7a-4c55-9e0d-2a8b3f71c6d4"
	folderID = "3c0d2b7e-5f6a-4e1d-8c9b-0a1b2c3d4e5f"
	movieRel = "Movies/Heat.1995.mkv"
)

type harness struct {
	t      *testing.T
	root   string
	movie  []byte
	index  *scan.Index
	server *Server
	http   *httptest.Server
	pub    ed25519.PublicKey
	priv   ed25519.PrivateKey
	kid    string

	mu     sync.Mutex
	now    time.Time
	jti    int
	remote string
}

func newHarness(t *testing.T) *harness {
	t.Helper()

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}

	sum := sha256.Sum256(pub)
	h := &harness{
		t:     t,
		root:  t.TempDir(),
		movie: bytes.Repeat([]byte("0123456789"), 100),
		index: scan.NewIndex(),
		pub:   pub,
		priv:  priv,
		kid:   hex.EncodeToString(sum[:])[:16],
		now:   time.Unix(1795900000, 0),
	}

	h.writeFile(movieRel, h.movie)
	h.rescan(nil)

	keys := []state.CloudKey{
		{Kid: h.kid, Pub: base64.RawURLEncoding.EncodeToString(pub)},
	}

	h.server = New(Config{
		WorkerID:   workerID,
		Index:      h.index,
		Verifier:   grant.NewVerifier(workerID, func() []state.CloudKey { return keys }, h.clock),
		Now:        h.clock,
		RemoteHost: h.remoteHost,
	})
	h.http = httptest.NewServer(h.server)
	t.Cleanup(h.http.Close)

	return h
}

func (h *harness) clock() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()

	return h.now
}

func (h *harness) remoteHost() string {
	h.mu.Lock()
	defer h.mu.Unlock()

	return h.remote
}

func (h *harness) setRemoteHost(host string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.remote = host
}

func (h *harness) advance(d time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.now = h.now.Add(d)
}

func (h *harness) writeFile(rel string, body []byte) {
	h.t.Helper()

	path := filepath.Join(h.root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		h.t.Fatalf("MkdirAll: %v", err)
	}

	if err := os.WriteFile(path, body, 0o644); err != nil {
		h.t.Fatalf("WriteFile: %v", err)
	}
}

// rescan indexes the root through the real scanner; facts may be nil.
func (h *harness) rescan(facts *scan.Facts) {
	h.t.Helper()

	items, err := scan.Scan(h.t.Context(), folderID, h.root, fixedProber{facts: facts}, nil)
	if err != nil {
		h.t.Fatalf("Scan: %v", err)
	}

	h.index.Put(folderID, h.root, items)
}

type fixedProber struct {
	facts *scan.Facts
}

func (p fixedProber) Probe(_ context.Context, _ string) (*scan.Facts, error) {
	return p.facts, nil
}

func pathHash(rel string) string {
	sum := sha256.Sum256([]byte(rel))

	return hex.EncodeToString(sum[:])
}

func (h *harness) claims(rel string) grant.Claims {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.jti++

	return grant.Claims{
		V:        1,
		Kid:      h.kid,
		Wid:      workerID,
		Folder:   folderID,
		Item:     1042,
		PathHash: pathHash(rel),
		Rev:      1,
		Kind:     "file",
		IAT:      h.now.Unix(),
		EXP:      h.now.Unix() + 60,
		JTI:      fmt.Sprintf("6f1c2f0e-8a52-4d3b-9a77-%012d", h.jti),
	}
}

func signWith(t *testing.T, priv ed25519.PrivateKey, claims grant.Claims) string {
	t.Helper()

	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}

	segment := base64.RawURLEncoding.EncodeToString(payload)

	return segment + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(priv, []byte(segment)))
}

func (h *harness) sign(claims grant.Claims) string {
	return signWith(h.t, h.priv, claims)
}

func (h *harness) postSession(raw string) *http.Response {
	h.t.Helper()

	body, err := json.Marshal(map[string]string{"grant": raw})
	if err != nil {
		h.t.Fatalf("Marshal: %v", err)
	}

	resp, err := http.Post(h.http.URL+"/v1/sessions", "application/json", bytes.NewReader(body))
	if err != nil {
		h.t.Fatalf("POST /v1/sessions: %v", err)
	}

	h.t.Cleanup(func() { _ = resp.Body.Close() })

	return resp
}

type sessionResponse struct {
	SessionURL string             `json:"session_url"`
	ExpiresAt  string             `json:"expires_at"`
	Subtitles  []subtitleResponse `json:"subtitles"`
}

type subtitleResponse struct {
	URL      string  `json:"url"`
	Language *string `json:"language"`
	Title    string  `json:"title"`
}

// openSession posts a fresh grant for rel and returns the session.
func (h *harness) openSession(rel string) sessionResponse {
	h.t.Helper()

	resp := h.postSession(h.sign(h.claims(rel)))
	if resp.StatusCode != http.StatusCreated {
		h.t.Fatalf("POST /v1/sessions = %d, want 201", resp.StatusCode)
	}

	var session sessionResponse
	if err := json.NewDecoder(resp.Body).Decode(&session); err != nil {
		h.t.Fatalf("decode session: %v", err)
	}

	return session
}

func (h *harness) do(method, url string, header map[string]string) *http.Response {
	h.t.Helper()

	req, err := http.NewRequestWithContext(h.t.Context(), method, url, nil)
	if err != nil {
		h.t.Fatalf("NewRequest: %v", err)
	}

	for name, value := range header {
		req.Header.Set(name, value)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, url, err)
	}

	h.t.Cleanup(func() { _ = resp.Body.Close() })

	return resp
}

func assertNoStore(t *testing.T, resp *http.Response) {
	t.Helper()

	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q on %d, want no-store", got, resp.StatusCode)
	}
}

func assertStatus(t *testing.T, resp *http.Response, want int) {
	t.Helper()

	if resp.StatusCode != want {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d (%s), want %d", resp.StatusCode, body, want)
	}

	assertNoStore(t, resp)
}

func errorCode(t *testing.T, resp *http.Response) string {
	t.Helper()

	if got := resp.Header.Get("Content-Type"); got != "application/json" {
		t.Fatalf("error Content-Type = %q, want application/json", got)
	}

	var body struct {
		Error string `json:"error"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode error body: %v", err)
	}

	if body.Error == "" {
		t.Fatal("error body has no error code")
	}

	return body.Error
}

func TestPingReportsIdentity(t *testing.T) {
	h := newHarness(t)

	resp := h.do(http.MethodGet, h.http.URL+"/v1/ping", nil)
	assertStatus(t, resp, http.StatusOK)

	var body struct {
		WorkerID string `json:"worker_id"`
		Protocol int    `json:"protocol"`
		Version  string `json:"version"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}

	if body.WorkerID != workerID || body.Protocol != version.Protocol || body.Version != version.Version {
		t.Fatalf("ping = %+v", body)
	}
}

func TestValidGrantOpensASessionThatServesARange(t *testing.T) {
	h := newHarness(t)

	session := h.openSession(movieRel)

	wantPrefix := h.http.URL + "/v1/s/"
	if !strings.HasPrefix(session.SessionURL, wantPrefix) || !strings.HasSuffix(session.SessionURL, "/stream") {
		t.Fatalf("session_url = %q, want %s<token>/stream", session.SessionURL, wantPrefix)
	}

	token := strings.TrimSuffix(strings.TrimPrefix(session.SessionURL, wantPrefix), "/stream")
	if raw, err := base64.RawURLEncoding.DecodeString(token); err != nil || len(raw) != 32 {
		t.Fatalf("token %q is not 32 random bytes in base64url", token)
	}

	resp := h.do(http.MethodGet, session.SessionURL, map[string]string{"Range": "bytes=0-99"})
	assertStatus(t, resp, http.StatusPartialContent)

	if got, want := resp.Header.Get("Content-Range"), fmt.Sprintf("bytes 0-99/%d", len(h.movie)); got != want {
		t.Fatalf("Content-Range = %q, want %q", got, want)
	}

	if got := resp.Header.Get("Content-Type"); got != "video/x-matroska" {
		t.Fatalf("Content-Type = %q", got)
	}

	etag := resp.Header.Get("ETag")
	if !strings.HasPrefix(etag, `"`) || !strings.HasSuffix(etag, `"`) || len(etag) < 3 {
		t.Fatalf("ETag = %q, want a strong quoted tag", etag)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}

	if !bytes.Equal(body, h.movie[:100]) {
		t.Fatalf("body = %q, want the first 100 bytes", body)
	}

	conditional := h.do(http.MethodGet, session.SessionURL, map[string]string{"If-None-Match": etag})
	assertStatus(t, conditional, http.StatusNotModified)
}

func TestSessionURLIsHTTPSOnlyForTheRemoteHost(t *testing.T) {
	const remote = "w-0123456789abcdef.watchools.com"

	forged := map[string]string{
		"X-Forwarded-Proto": "https",
		"X-Forwarded-Host":  remote,
		"Forwarded":         "proto=https;host=" + remote,
	}

	cases := []struct {
		name   string
		remote string
		host   string
		header map[string]string
		want   string
	}{
		{"the remote host", remote, remote, nil, "https://" + remote},
		{"the remote host with a port", remote, remote + ":443", nil, "https://" + remote},
		{"the remote host in another case", remote, "W-0123456789ABCDEF.watchools.com", nil, "https://" + remote},
		{"a reverse proxy host with a port", "media.example.com:8443", "media.example.com", nil,
			"https://media.example.com:8443"},
		{"a LAN host claiming https", remote, "192.168.1.20:8737", forged, "http://192.168.1.20:8737"},
		{"a LAN host without a remote", "", "192.168.1.20:8737", nil, "http://192.168.1.20:8737"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.setRemoteHost(tc.remote)

			body, err := json.Marshal(map[string]string{"grant": h.sign(h.claims(movieRel))})
			if err != nil {
				t.Fatalf("Marshal: %v", err)
			}

			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, h.http.URL+"/v1/sessions",
				bytes.NewReader(body))
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}

			req.Host = tc.host
			for name, value := range tc.header {
				req.Header.Set(name, value)
			}

			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("POST /v1/sessions: %v", err)
			}
			defer resp.Body.Close()

			assertStatus(t, resp, http.StatusCreated)

			var session sessionResponse
			if err := json.NewDecoder(resp.Body).Decode(&session); err != nil {
				t.Fatalf("decode session: %v", err)
			}

			token := strings.TrimSuffix(strings.TrimPrefix(session.SessionURL, tc.want+"/v1/s/"), "/stream")
			if session.SessionURL != tc.want+"/v1/s/"+token+"/stream" || token == "" || strings.Contains(token, "/") {
				t.Fatalf("session_url = %q, want %s/v1/s/<token>/stream", session.SessionURL, tc.want)
			}
		})
	}
}

func TestUnsatisfiableRangeIsStillNoStore(t *testing.T) {
	h := newHarness(t)
	session := h.openSession(movieRel)

	resp := h.do(http.MethodGet, session.SessionURL, map[string]string{"Range": "bytes=999999999-"})
	assertStatus(t, resp, http.StatusRequestedRangeNotSatisfiable)
}

func TestHeadReturnsTheLength(t *testing.T) {
	h := newHarness(t)
	session := h.openSession(movieRel)

	resp := h.do(http.MethodHead, session.SessionURL, nil)
	assertStatus(t, resp, http.StatusOK)

	if got := resp.Header.Get("Content-Length"); got != strconv.Itoa(len(h.movie)) {
		t.Fatalf("Content-Length = %q, want %d", got, len(h.movie))
	}

	if got := resp.Header.Get("Accept-Ranges"); got != "bytes" {
		t.Fatalf("Accept-Ranges = %q, want bytes", got)
	}
}

func TestSessionRejectsBadGrantsWith401(t *testing.T) {
	h := newHarness(t)

	_, attacker, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}

	unknownKid := h.claims(movieRel)
	unknownKid.Kid = "0000000000000000"

	otherWorker := h.claims(movieRel)
	otherWorker.Wid = "0b6e9c2a-1111-4222-8333-444455556666"

	expired := h.claims(movieRel)
	expired.IAT -= 600
	expired.EXP = expired.IAT + 60

	cases := map[string]struct {
		raw  string
		code string
	}{
		"forged signature": {signWith(t, attacker, h.claims(movieRel)), "bad_signature"},
		"unknown kid":      {h.sign(unknownKid), "unknown_key"},
		"other worker":     {h.sign(otherWorker), "wrong_worker"},
		"expired":          {h.sign(expired), "expired"},
		"not a grant":      {"garbage", "malformed_grant"},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			resp := h.postSession(tc.raw)
			assertStatus(t, resp, http.StatusUnauthorized)

			if code := errorCode(t, resp); code != tc.code {
				t.Fatalf("error = %q, want %q", code, tc.code)
			}
		})
	}
}

func TestSessionRejectsAReusedJTI(t *testing.T) {
	h := newHarness(t)
	raw := h.sign(h.claims(movieRel))

	assertStatus(t, h.postSession(raw), http.StatusCreated)

	resp := h.postSession(raw)
	assertStatus(t, resp, http.StatusUnauthorized)

	if code := errorCode(t, resp); code != "replayed" {
		t.Fatalf("error = %q, want replayed", code)
	}
}

func TestSessionRejectsAnUnknownPathHash(t *testing.T) {
	h := newHarness(t)

	resp := h.postSession(h.sign(h.claims("Movies/Not.Indexed.mkv")))
	assertStatus(t, resp, http.StatusNotFound)

	if code := errorCode(t, resp); code != "not_found" {
		t.Fatalf("error = %q, want not_found", code)
	}
}

func TestSessionRejectsABadRequestBody(t *testing.T) {
	h := newHarness(t)

	cases := map[string]struct {
		body   string
		status int
	}{
		"not json":   {"grant=x", http.StatusBadRequest},
		"no grant":   {`{}`, http.StatusBadRequest},
		"too large":  {`{"grant":"` + strings.Repeat("a", 17<<10) + `"}`, http.StatusRequestEntityTooLarge},
		"two values": {`{"grant":"a"}{"grant":"b"}`, http.StatusBadRequest},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			resp, err := http.Post(h.http.URL+"/v1/sessions", "application/json", strings.NewReader(tc.body))
			if err != nil {
				t.Fatalf("POST: %v", err)
			}
			defer resp.Body.Close()

			assertStatus(t, resp, tc.status)
			errorCode(t, resp)
		})
	}
}

func TestStreamRefusesAFileSwappedForASymlinkOutOfTheRoot(t *testing.T) {
	h := newHarness(t)
	session := h.openSession(movieRel)

	outside := filepath.Join(t.TempDir(), "secret.mkv")
	if err := os.WriteFile(outside, []byte("outside the root"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	moviePath := filepath.Join(h.root, filepath.FromSlash(movieRel))
	if err := os.Remove(moviePath); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	if err := os.Symlink(outside, moviePath); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	resp := h.do(http.MethodGet, session.SessionURL, nil)
	assertStatus(t, resp, http.StatusNotFound)

	body, _ := io.ReadAll(resp.Body)
	if bytes.Contains(body, []byte("outside the root")) {
		t.Fatal("served bytes from outside the root")
	}
}

func TestStreamRefusesASymlinkInsideTheRoot(t *testing.T) {
	h := newHarness(t)
	session := h.openSession(movieRel)

	h.writeFile("Movies/Other.mkv", []byte("another indexed-looking file"))

	moviePath := filepath.Join(h.root, filepath.FromSlash(movieRel))
	if err := os.Remove(moviePath); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	if err := os.Symlink("Other.mkv", moviePath); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	assertStatus(t, h.do(http.MethodGet, session.SessionURL, nil), http.StatusNotFound)
}

func TestStreamRefusesAFileReplacedByADirectory(t *testing.T) {
	h := newHarness(t)
	session := h.openSession(movieRel)

	moviePath := filepath.Join(h.root, filepath.FromSlash(movieRel))
	if err := os.Remove(moviePath); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	if err := os.Mkdir(moviePath, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}

	assertStatus(t, h.do(http.MethodGet, session.SessionURL, nil), http.StatusNotFound)
}

func TestRescanThatDropsTheFileEndsTheSession(t *testing.T) {
	h := newHarness(t)
	session := h.openSession(movieRel)

	if err := os.Remove(filepath.Join(h.root, filepath.FromSlash(movieRel))); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	h.rescan(nil)

	assertStatus(t, h.do(http.MethodGet, session.SessionURL, nil), http.StatusNotFound)
}

// signForFolder signs a fresh grant for rel in folder.
func (h *harness) signForFolder(rel, folder string) string {
	claims := h.claims(rel)
	claims.Folder = folder

	return h.sign(claims)
}

func TestTheSameRelativePathInTwoFoldersServesEachFoldersOwnFile(t *testing.T) {
	h := newHarness(t)

	// 1. A second folder holding a different file under the same relative path.
	otherFolder := "7e4a1b2c-0d3e-4f5a-8b6c-9d0e1f2a3b4c"
	otherRoot := t.TempDir()
	otherMovie := bytes.Repeat([]byte("abcdefghij"), 100)
	otherPath := filepath.Join(otherRoot, filepath.FromSlash(movieRel))

	if err := os.MkdirAll(filepath.Dir(otherPath), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	if err := os.WriteFile(otherPath, otherMovie, 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	items, err := scan.Scan(t.Context(), otherFolder, otherRoot, nil, nil)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}

	h.index.Put(otherFolder, otherRoot, items)

	// 2. Each grant streams the file of the folder it names.
	open := func(folder string) string {
		resp := h.postSession(h.signForFolder(movieRel, folder))
		assertStatus(t, resp, http.StatusCreated)

		var session sessionResponse
		if err := json.NewDecoder(resp.Body).Decode(&session); err != nil {
			t.Fatalf("decode session: %v", err)
		}

		return session.SessionURL
	}

	body := func(url string) []byte {
		resp := h.do(http.MethodGet, url, nil)
		assertStatus(t, resp, http.StatusOK)

		got, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}

		return got
	}

	first := open(folderID)
	second := open(otherFolder)

	if !bytes.Equal(body(first), h.movie) {
		t.Fatal("the first folder's grant streamed another folder's file")
	}

	if !bytes.Equal(body(second), otherMovie) {
		t.Fatal("the second folder's grant streamed another folder's file")
	}

	// 3. Dropping one folder leaves the other servable.
	h.index.Remove(otherFolder)

	if !bytes.Equal(body(first), h.movie) {
		t.Fatal("removing one folder broke the other folder's session")
	}

	assertStatus(t, h.do(http.MethodGet, second, nil), http.StatusNotFound)
	assertStatus(t, h.postSession(h.signForFolder(movieRel, otherFolder)), http.StatusNotFound)
}

func TestRevokedSessionsAre404(t *testing.T) {
	h := newHarness(t)

	first := h.sign(h.claims(movieRel))
	keep := h.openSession(movieRel)

	resp := h.postSession(first)
	assertStatus(t, resp, http.StatusCreated)

	var revoked sessionResponse
	if err := json.NewDecoder(resp.Body).Decode(&revoked); err != nil {
		t.Fatalf("decode: %v", err)
	}

	firstClaims := decodeClaims(t, first)
	h.server.RevokeJTI(firstClaims.JTI)

	assertStatus(t, h.do(http.MethodGet, revoked.SessionURL, nil), http.StatusNotFound)
	assertStatus(t, h.do(http.MethodGet, keep.SessionURL, nil), http.StatusOK)

	h.server.RevokeAll()

	assertStatus(t, h.do(http.MethodGet, keep.SessionURL, nil), http.StatusNotFound)
}

func decodeClaims(t *testing.T, raw string) grant.Claims {
	t.Helper()

	segment, _, _ := strings.Cut(raw, ".")

	payload, err := base64.RawURLEncoding.DecodeString(segment)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}

	var claims grant.Claims
	if err := json.Unmarshal(payload, &claims); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}

	return claims
}

func TestUnknownTokenIs404(t *testing.T) {
	h := newHarness(t)

	resp := h.do(http.MethodGet, h.http.URL+"/v1/s/AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA/stream", nil)
	assertStatus(t, resp, http.StatusNotFound)
	errorCode(t, resp)
}

func TestRevokeAllCutsAStreamInFlight(t *testing.T) {
	h := newHarness(t)

	// 1. Larger than the socket buffers on both ends, so the copy is still
	// running when the revoke lands.
	big := bytes.Repeat([]byte("0123456789abcdef"), 2<<20)
	h.writeFile("Movies/Big.mkv", big)
	h.rescan(nil)

	session := h.openSession("Movies/Big.mkv")
	resp := h.do(http.MethodGet, session.SessionURL, nil)
	assertStatus(t, resp, http.StatusOK)

	// 2. One chunk arrives, then the session is revoked.
	chunk := make([]byte, 32<<10)
	if _, err := io.ReadFull(resp.Body, chunk); err != nil {
		t.Fatalf("read the first chunk: %v", err)
	}

	h.server.RevokeAll()

	// 3. The rest of the body errors or ends short of Content-Length.
	rest, err := io.ReadAll(resp.Body)
	if err == nil && int64(len(chunk)+len(rest)) == resp.ContentLength {
		t.Fatalf("the whole %d bytes arrived after the session was revoked", resp.ContentLength)
	}
}

func TestEveryRouteIsNoStore(t *testing.T) {
	h := newHarness(t)

	assertStatus(t, h.do(http.MethodGet, h.http.URL+"/nope", nil), http.StatusNotFound)
	assertStatus(t, h.do(http.MethodDelete, h.http.URL+"/v1/ping", nil), http.StatusMethodNotAllowed)
}

func TestSessionLifetimeFollowsTheDuration(t *testing.T) {
	cases := []struct {
		name     string
		duration float64
		want     time.Duration
	}{
		{"unknown duration gets the floor", 0, 6 * time.Hour},
		{"short film gets the floor", 2 * 3600, 6 * time.Hour},
		{"long film gets one and a half times", 10 * 3600, 15 * time.Hour},
		{"marathon is capped", 20 * 3600, 24 * time.Hour},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.rescan(&scan.Facts{Duration: tc.duration})

			start := h.clock()
			session := h.openSession(movieRel)

			want := start.Add(tc.want).UTC().Format(time.RFC3339)
			if session.ExpiresAt != want {
				t.Fatalf("expires_at = %q, want %q", session.ExpiresAt, want)
			}

			h.advance(tc.want - time.Second)
			assertStatus(t, h.do(http.MethodHead, session.SessionURL, nil), http.StatusOK)

			h.advance(time.Second)
			assertStatus(t, h.do(http.MethodHead, session.SessionURL, nil), http.StatusNotFound)
		})
	}
}

// writeSidecars writes rel -> body below the root and rescans.
func (h *harness) writeSidecars(files map[string][]byte) {
	h.t.Helper()

	for rel, body := range files {
		h.writeFile(rel, body)
	}

	h.rescan(nil)
}

// subtitleBase is the session URL without /stream: the prefix of its
// subtitle URLs.
func subtitleBase(session sessionResponse) string {
	return strings.TrimSuffix(session.SessionURL, "/stream")
}

func assertTextBody(t *testing.T, resp *http.Response, wantType, wantBody string) {
	t.Helper()

	assertStatus(t, resp, http.StatusOK)

	mediaType, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || mediaType != wantType || params["charset"] != "utf-8" {
		t.Fatalf("Content-Type = %q, want %s with charset utf-8", resp.Header.Get("Content-Type"), wantType)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}

	if string(body) != wantBody {
		t.Fatalf("body = %q, want %q", body, wantBody)
	}
}

func TestSessionListsSubtitlesOnTheSessionBase(t *testing.T) {
	const remote = "w-0123456789abcdef.watchools.com"

	h := newHarness(t)
	h.writeSidecars(map[string][]byte{
		"Movies/Heat.1995.Commentary.vtt": []byte("WEBVTT\n"),
		"Movies/Heat.1995.tr.srt":         []byte("1\n"),
		"Movies/Other.srt":                []byte("not this film's"),
	})

	// 1. On the LAN the subtitles sit on the session's http base.
	session := h.openSession(movieRel)
	base := subtitleBase(session)

	if len(session.Subtitles) != 2 {
		t.Fatalf("subtitles = %+v, want two", session.Subtitles)
	}

	first, second := session.Subtitles[0], session.Subtitles[1]
	if first.URL != base+"/subs/0" || first.Language != nil || first.Title != "Commentary" {
		t.Fatalf("subtitles[0] = %+v, want %s/subs/0, no language, Commentary", first, base)
	}

	if second.URL != base+"/subs/1" || second.Language == nil || *second.Language != "tr" || second.Title != "SRT" {
		t.Fatalf("subtitles[1] = %+v, want %s/subs/1, tr, SRT", second, base)
	}

	// 2. Through the remote host they are https on that host, like session_url.
	h.setRemoteHost(remote)

	body, err := json.Marshal(map[string]string{"grant": h.sign(h.claims(movieRel))})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, h.http.URL+"/v1/sessions",
		bytes.NewReader(body))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}

	req.Host = remote

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/sessions: %v", err)
	}
	defer resp.Body.Close()

	assertStatus(t, resp, http.StatusCreated)

	var remoteSession sessionResponse
	if err := json.NewDecoder(resp.Body).Decode(&remoteSession); err != nil {
		t.Fatalf("decode session: %v", err)
	}

	remoteBase := subtitleBase(remoteSession)
	if !strings.HasPrefix(remoteBase, "https://"+remote+"/v1/s/") || len(remoteSession.Subtitles) != 2 ||
		remoteSession.Subtitles[0].URL != remoteBase+"/subs/0" {
		t.Fatalf("remote session = %+v, want subtitles on https://%s", remoteSession, remote)
	}
}

func TestASessionWithoutSidecarsListsAnEmptyArray(t *testing.T) {
	h := newHarness(t)

	resp := h.postSession(h.sign(h.claims(movieRel)))
	assertStatus(t, resp, http.StatusCreated)

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}

	if !bytes.Contains(body, []byte(`"subtitles":[]`)) {
		t.Fatalf("session = %s, want an empty subtitles array", body)
	}
}

func TestSubtitlesAreServedAsUTF8Text(t *testing.T) {
	h := newHarness(t)

	// "Karşı" in cp1254 (ş 0xFE, ı 0xFD), and "şı" in UTF-16LE with its BOM.
	const vtt = "WEBVTT\n\n00:01.000 --> 00:02.000\nşı\n"

	h.writeSidecars(map[string][]byte{
		"Movies/Heat.1995.en.srt": []byte("1\nKar\xfe\xfd\n"),
		"Movies/Heat.1995.tr.srt": []byte("1\nMerhaba dünya\n"),
		"Movies/Heat.1995.uk.srt": {0xff, 0xfe, 0x5f, 0x01, 0x31, 0x01},
		"Movies/Heat.1995.vtt":    []byte(vtt),
	})

	base := subtitleBase(h.openSession(movieRel))

	assertTextBody(t, h.do(http.MethodGet, base+"/subs/0", nil), "text/plain", "1\nKarşı\n")
	assertTextBody(t, h.do(http.MethodGet, base+"/subs/1", nil), "text/plain", "1\nMerhaba dünya\n")
	assertTextBody(t, h.do(http.MethodGet, base+"/subs/2", nil), "text/plain", "şı")
	assertTextBody(t, h.do(http.MethodGet, base+"/subs/3", nil), "text/vtt", vtt)

	for _, n := range []string{"4", "9", "-1", "01", "abc"} {
		resp := h.do(http.MethodGet, base+"/subs/"+n, nil)
		assertStatus(t, resp, http.StatusNotFound)
		errorCode(t, resp)
	}
}

func TestSubtitlesNeedALiveSession(t *testing.T) {
	h := newHarness(t)
	h.writeSidecars(map[string][]byte{
		"Movies/Heat.1995.tr.srt": []byte("1\n"),
	})

	// 1. Expired.
	expired := subtitleBase(h.openSession(movieRel))
	assertStatus(t, h.do(http.MethodGet, expired+"/subs/0", nil), http.StatusOK)

	h.advance(sessionFloor)
	assertStatus(t, h.do(http.MethodGet, expired+"/subs/0", nil), http.StatusNotFound)

	// 2. Revoked.
	revoked := subtitleBase(h.openSession(movieRel))
	assertStatus(t, h.do(http.MethodGet, revoked+"/subs/0", nil), http.StatusOK)

	h.server.RevokeAll()
	assertStatus(t, h.do(http.MethodGet, revoked+"/subs/0", nil), http.StatusNotFound)

	// 3. Never issued.
	unknown := h.http.URL + "/v1/s/AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA/subs/0"
	assertStatus(t, h.do(http.MethodGet, unknown, nil), http.StatusNotFound)
}

func TestARescanAddingASidecarDoesNotShiftAnOpenSessionsSubtitles(t *testing.T) {
	h := newHarness(t)
	h.writeSidecars(map[string][]byte{
		"Movies/Heat.1995.tr.srt": []byte("1\nTurkish\n"),
	})

	// 1. The session lists tr at subs/0.
	base := subtitleBase(h.openSession(movieRel))
	assertTextBody(t, h.do(http.MethodGet, base+"/subs/0", nil), "text/plain", "1\nTurkish\n")

	// 2. A rescan finds a sidecar that sorts first; the open session still
	// serves the file it listed, and knows no position it never listed.
	h.writeSidecars(map[string][]byte{
		"Movies/Heat.1995.en.srt": []byte("1\nEnglish\n"),
	})

	assertTextBody(t, h.do(http.MethodGet, base+"/subs/0", nil), "text/plain", "1\nTurkish\n")
	assertStatus(t, h.do(http.MethodGet, base+"/subs/1", nil), http.StatusNotFound)

	// 3. A session opened after the rescan lists the new order.
	fresh := subtitleBase(h.openSession(movieRel))
	assertTextBody(t, h.do(http.MethodGet, fresh+"/subs/0", nil), "text/plain", "1\nEnglish\n")
}

func TestSubtitleSwappedForASymlinkOutOfTheRootIsRefused(t *testing.T) {
	h := newHarness(t)
	h.writeSidecars(map[string][]byte{
		"Movies/Heat.1995.tr.srt": []byte("1\n"),
	})

	base := subtitleBase(h.openSession(movieRel))

	outside := filepath.Join(t.TempDir(), "secret.srt")
	if err := os.WriteFile(outside, []byte("outside the root"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	sidecar := filepath.Join(h.root, "Movies", "Heat.1995.tr.srt")
	if err := os.Remove(sidecar); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	if err := os.Symlink(outside, sidecar); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	resp := h.do(http.MethodGet, base+"/subs/0", nil)
	assertStatus(t, resp, http.StatusNotFound)

	body, _ := io.ReadAll(resp.Body)
	if bytes.Contains(body, []byte("outside the root")) {
		t.Fatal("served bytes from outside the root")
	}
}

func TestASidecarPathLeavingTheRootOrNotASubtitleIsRefused(t *testing.T) {
	h := newHarness(t)

	secret := filepath.Join(filepath.Dir(h.root), "secret.srt")
	if err := os.WriteFile(secret, []byte("outside the root"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	h.index.Put(folderID, h.root, []scan.Item{
		{
			PathHash: pathHash(movieRel),
			RawRel:   movieRel,
			Size:     int64(len(h.movie)),
			Subtitles: []scan.Sidecar{
				{RawRel: "../secret.srt", Title: "SRT"},
				{RawRel: movieRel, Title: "MKV"},
			},
		},
	})

	base := subtitleBase(h.openSession(movieRel))

	for _, n := range []string{"0", "1"} {
		resp := h.do(http.MethodGet, base+"/subs/"+n, nil)
		assertStatus(t, resp, http.StatusNotFound)

		body, _ := io.ReadAll(resp.Body)
		if bytes.Contains(body, []byte("outside the root")) || bytes.Contains(body, h.movie[:20]) {
			t.Fatalf("subs/%s served a file that is not an indexed subtitle", n)
		}
	}
}
