// Package grant verifies the short-lived grants the cloud signs so the app
// can open one indexed file on this worker.
package grant

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/watchools/worker/internal/state"
)

// Typed verification failures. Every error Verify returns wraps exactly one
// of them; the LAN server answers each with 401.
var (
	ErrMalformed  = errors.New("grant: malformed")
	ErrSignature  = errors.New("grant: bad signature")
	ErrUnknownKey = errors.New("grant: unknown key")
	ErrWorker     = errors.New("grant: wrong worker")
	ErrExpired    = errors.New("grant: expired")
	ErrReplay     = errors.New("grant: jti already used")
)

// Slack is the clock skew tolerated on both iat and exp.
const Slack = 30 * time.Second

const payloadVersion = 1

// Kind says what a grant opens.
type Kind string

const (
	// KindFile opens the file itself; its claims carry no Play.
	KindFile Kind = "file"
	// KindStream opens the file as the backend's Play says; its claims
	// always carry a valid Play.
	KindStream Kind = "stream"
)

// encoding is RFC 4648 base64url without padding; Strict rejects the
// non-canonical encodings that would let one signature cover two strings.
var encoding = base64.RawURLEncoding.Strict()

// Claims is the signed payload of a grant.
type Claims struct {
	V   int    `json:"v"`
	Kid string `json:"kid"`
	// Wid is the worker id (a UUID) the grant was issued for.
	Wid string `json:"wid"`
	// Folder is the folder id (a UUID) the item was scanned from: a
	// path_hash is unique only within its folder.
	Folder string `json:"folder"`
	// Item is the cloud's integer item id.
	Item     int64  `json:"item"`
	PathHash string `json:"path_hash"`
	Rev      int    `json:"rev"`
	Kind     Kind   `json:"kind"`
	// IAT and EXP are unix seconds on the cloud's clock.
	IAT int64  `json:"iat"`
	EXP int64  `json:"exp"`
	JTI string `json:"jti"`
	// Play is the decoded play claim: non-nil exactly when Kind is
	// KindStream, nil for KindFile.
	Play *Play `json:"play,omitempty"`
}

// Verifier checks grants against the pinned cloud keys and remembers every
// jti it accepted until that grant expires. It is safe for concurrent use.
type Verifier struct {
	workerID string
	keys     func() []state.CloudKey
	now      func() time.Time

	mu sync.Mutex
	// spent maps an accepted jti to its exp in unix seconds.
	spent map[string]int64
}

// NewVerifier builds a Verifier for workerID. keys is read on every Verify,
// so a key rotation from a poll applies at once. now must already apply the
// cloud clock offset (local time plus state.ClockOffset), because iat and exp
// are cloud timestamps.
func NewVerifier(workerID string, keys func() []state.CloudKey, now func() time.Time) *Verifier {
	return &Verifier{
		workerID: workerID,
		keys:     keys,
		now:      now,
		spent:    map[string]int64{},
	}
}

// Verify checks raw (`<b64url payload>.<b64url sig>`) and returns its claims.
// The signature is checked before any claim is trusted, and the jti is spent
// only when every other check passed, so a rejected grant never burns the
// jti of the genuine one. The error wraps one of the Err values and never
// carries the grant text.
func (v *Verifier) Verify(raw string) (Claims, error) {
	// 1. Decode both segments; the signature covers the payload text as sent.
	segment, sig, claims, err := decode(raw)
	if err != nil {
		return Claims{}, err
	}

	// 2. Authenticate with the pinned key the payload names.
	pub, ok := v.publicKey(claims.Kid)
	if !ok {
		return Claims{}, fmt.Errorf("%w: kid %q", ErrUnknownKey, claims.Kid)
	}

	if len(sig) != ed25519.SignatureSize || !ed25519.Verify(pub, []byte(segment), sig) {
		return Claims{}, ErrSignature
	}

	// 3. Check what the authenticated claims say.
	if err := v.checkClaims(claims); err != nil {
		return Claims{}, err
	}

	// 4. Spend the jti last.
	if err := v.spend(claims); err != nil {
		return Claims{}, err
	}

	return claims, nil
}

func decode(raw string) (string, []byte, Claims, error) {
	segment, sigText, ok := strings.Cut(raw, ".")
	if !ok || strings.Contains(sigText, ".") {
		return "", nil, Claims{}, fmt.Errorf("%w: want two segments", ErrMalformed)
	}

	payload, err := encoding.DecodeString(segment)
	if err != nil {
		return "", nil, Claims{}, fmt.Errorf("%w: payload encoding", ErrMalformed)
	}

	sig, err := encoding.DecodeString(sigText)
	if err != nil {
		return "", nil, Claims{}, fmt.Errorf("%w: signature encoding", ErrMalformed)
	}

	var claims Claims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return "", nil, Claims{}, fmt.Errorf("%w: payload json", ErrMalformed)
	}

	return segment, sig, claims, nil
}

// publicKey finds the pinned key for kid. A key whose pub does not decode to
// 32 bytes is skipped, because ed25519.Verify panics on a wrong length.
func (v *Verifier) publicKey(kid string) (ed25519.PublicKey, bool) {
	for _, key := range v.keys() {
		if key.Kid != kid {
			continue
		}

		pub, err := encoding.DecodeString(key.Pub)
		if err == nil && len(pub) == ed25519.PublicKeySize {
			return ed25519.PublicKey(pub), true
		}
	}

	return nil, false
}

func (v *Verifier) checkClaims(claims Claims) error {
	switch {
	case claims.V != payloadVersion:
		return fmt.Errorf("%w: version %d", ErrMalformed, claims.V)
	case claims.Kind != KindFile && claims.Kind != KindStream:
		return fmt.Errorf("%w: kind %q", ErrMalformed, claims.Kind)
	case claims.JTI == "" || claims.Folder == "" || claims.PathHash == "" || claims.EXP < claims.IAT:
		return fmt.Errorf("%w: missing or inconsistent claims", ErrMalformed)
	case claims.Wid != v.workerID:
		return ErrWorker
	}

	if err := checkPlay(claims); err != nil {
		return err
	}

	now := v.now()
	if now.After(time.Unix(claims.EXP, 0).Add(Slack)) || now.Before(time.Unix(claims.IAT, 0).Add(-Slack)) {
		return ErrExpired
	}

	return nil
}

// checkPlay holds a play claim to its kind: a stream grant needs a valid
// one, and a file grant must not carry one, so a file session never runs on
// a decision nobody checked.
func checkPlay(claims Claims) error {
	if claims.Kind == KindFile {
		if claims.Play != nil {
			return fmt.Errorf("%w: file grant with a play", ErrMalformed)
		}

		return nil
	}

	if claims.Play == nil {
		return fmt.Errorf("%w: stream grant without a play", ErrMalformed)
	}

	return claims.Play.validate()
}

// spend records claims.JTI and drops the jtis of grants that can no longer
// pass the expiry check, which keeps the set as small as the live grants.
func (v *Verifier) spend(claims Claims) error {
	v.mu.Lock()
	defer v.mu.Unlock()

	cutoff := v.now().Add(-Slack).Unix()
	for jti, exp := range v.spent {
		if exp < cutoff {
			delete(v.spent, jti)
		}
	}

	if _, used := v.spent[claims.JTI]; used {
		return ErrReplay
	}

	v.spent[claims.JTI] = claims.EXP

	return nil
}

func (v *Verifier) spentCount() int {
	v.mu.Lock()
	defer v.mu.Unlock()

	return len(v.spent)
}
