package serve

import (
	"crypto/rand"
	"encoding/base64"
	"sync"
	"time"

	"github.com/watchools/worker/internal/scan"
)

const (
	tokenBytes = 32

	sessionFloor   = 6 * time.Hour
	sessionCeiling = 24 * time.Hour
)

// session is one opened grant. It holds the folder and the path_hash, not a
// path, so the file is resolved through the index on every request and a
// rescan that drops the file ends the session.
type session struct {
	folderID string
	pathHash string
	jti      string
	expires  time.Time
	// subtitles are the video's sidecars as the session answer listed them:
	// subs/{n} serves subtitles[n], so a rescan that adds or drops a sidecar
	// cannot make a listed position serve another file.
	subtitles []scan.Sidecar
}

// sessions is the in-memory session table, keyed by bearer token. A restart
// forgets every session by design. It is safe for concurrent use.
type sessions struct {
	mu      sync.Mutex
	byToken map[string]session
}

func newSessions() *sessions {
	return &sessions{byToken: map[string]session{}}
}

// sessionLifetime is one and a half times the running time, so a paused or
// rewound film keeps playing, between a 6 hour floor and a 24 hour cap.
// durationSeconds is 0 when unknown.
func sessionLifetime(durationSeconds float64) time.Duration {
	lifetime := time.Duration(durationSeconds * 1.5 * float64(time.Second))

	return min(max(lifetime, sessionFloor), sessionCeiling)
}

// open stores opened under a fresh random token and returns the token.
// Expired sessions are swept here, so the table never outgrows the live ones.
func (s *sessions) open(opened session, now time.Time) string {
	token := randomToken()

	s.mu.Lock()
	defer s.mu.Unlock()

	for key, existing := range s.byToken {
		if !now.Before(existing.expires) {
			delete(s.byToken, key)
		}
	}

	s.byToken[token] = opened

	return token
}

// find returns the live session for token; an expired one is dropped.
func (s *sessions) find(token string, now time.Time) (session, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	found, ok := s.byToken[token]
	if !ok {
		return session{}, false
	}

	if !now.Before(found.expires) {
		delete(s.byToken, token)

		return session{}, false
	}

	return found, true
}

func (s *sessions) revokeAll() {
	s.mu.Lock()
	defer s.mu.Unlock()

	clear(s.byToken)
}

func (s *sessions) revokeJTI(jti string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for token, existing := range s.byToken {
		if existing.jti == jti {
			delete(s.byToken, token)
		}
	}
}

// randomToken returns 32 bytes from crypto/rand in base64url. rand.Read
// never returns an error and crashes the program if the source fails.
func randomToken() string {
	raw := make([]byte, tokenBytes)
	_, _ = rand.Read(raw)

	return base64.RawURLEncoding.EncodeToString(raw)
}
