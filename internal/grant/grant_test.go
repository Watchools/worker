package grant

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/watchools/worker/internal/state"
)

const workerID = "9d2f6c1e-4b7a-4c55-9e0d-2a8b3f71c6d4"

var issuedAt = time.Unix(1795900000, 0)

type testKey struct {
	kid  string
	pub  ed25519.PublicKey
	priv ed25519.PrivateKey
}

func newTestKey(t *testing.T) testKey {
	t.Helper()

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}

	sum := sha256.Sum256(pub)

	return testKey{kid: hex.EncodeToString(sum[:])[:16], pub: pub, priv: priv}
}

func (k testKey) cloudKey() state.CloudKey {
	return state.CloudKey{Kid: k.kid, Pub: base64.RawURLEncoding.EncodeToString(k.pub)}
}

func validClaims(k testKey) Claims {
	return Claims{
		V:        1,
		Kid:      k.kid,
		Wid:      workerID,
		Folder:   "3c0d2b7e-5f6a-4e1d-8c9b-0a1b2c3d4e5f",
		Item:     1042,
		PathHash: strings.Repeat("ab", 32),
		Rev:      1,
		Kind:     KindFile,
		IAT:      issuedAt.Unix(),
		EXP:      issuedAt.Unix() + 60,
		JTI:      "6f1c2f0e-8a52-4d3b-9a77-3c5e1b2d4f10",
	}
}

func signPayload(k testKey, payload []byte) string {
	segment := base64.RawURLEncoding.EncodeToString(payload)
	sig := ed25519.Sign(k.priv, []byte(segment))

	return segment + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func sign(t *testing.T, k testKey, claims Claims) string {
	t.Helper()

	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}

	return signPayload(k, payload)
}

func newVerifier(now *time.Time, keys ...state.CloudKey) *Verifier {
	return NewVerifier(
		workerID,
		func() []state.CloudKey { return keys },
		func() time.Time { return *now },
	)
}

func TestVerifyAcceptsAValidGrant(t *testing.T) {
	key := newTestKey(t)
	now := issuedAt.Add(time.Second)
	claims := validClaims(key)

	got, err := newVerifier(&now, key.cloudKey()).Verify(sign(t, key, claims))
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}

	if got != claims {
		t.Fatalf("claims = %+v, want %+v", got, claims)
	}
}

func TestVerifyPicksTheKeyByKid(t *testing.T) {
	retired := newTestKey(t)
	current := newTestKey(t)
	now := issuedAt

	verifier := newVerifier(&now, retired.cloudKey(), current.cloudKey())
	if _, err := verifier.Verify(sign(t, current, validClaims(current))); err != nil {
		t.Fatalf("Verify: %v", err)
	}
}

func TestVerifyRejectsAForgedOrTamperedGrant(t *testing.T) {
	key := newTestKey(t)
	attacker := newTestKey(t)
	now := issuedAt

	forgedClaims := validClaims(key)
	forged := sign(t, attacker, forgedClaims)

	genuine := sign(t, key, validClaims(key))
	segment, sig, _ := strings.Cut(genuine, ".")

	otherClaims := validClaims(key)
	otherClaims.PathHash = strings.Repeat("cd", 32)
	otherSegment, _, _ := strings.Cut(sign(t, attacker, otherClaims), ".")

	cases := map[string]string{
		"signed by another key":    forged,
		"payload swapped":          otherSegment + "." + sig,
		"signature over the JSON":  segment + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(key.priv, []byte(`{}`))),
		"signature bit flipped":    segment + "." + flipFirstChar(sig),
		"signature truncated":      segment + "." + sig[:len(sig)-4],
		"signature empty":          segment + ".",
		"signature not base64url":  segment + "." + strings.Repeat("*", len(sig)),
		"signature padded base64":  segment + "." + base64.URLEncoding.EncodeToString(mustDecode(t, sig)),
		"signature standard alpha": segment + "." + base64.RawStdEncoding.EncodeToString(mustDecode(t, sig)) + "+/",
	}

	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := newVerifier(&now, key.cloudKey()).Verify(raw)
			if !errors.Is(err, ErrSignature) && !errors.Is(err, ErrMalformed) {
				t.Fatalf("err = %v, want ErrSignature or ErrMalformed", err)
			}
		})
	}

	if _, err := newVerifier(&now, key.cloudKey()).Verify(forged); !errors.Is(err, ErrSignature) {
		t.Fatalf("a valid-looking grant signed by another key: err = %v, want ErrSignature", err)
	}
}

func flipFirstChar(s string) string {
	if s[0] == 'A' {
		return "B" + s[1:]
	}

	return "A" + s[1:]
}

func mustDecode(t *testing.T, s string) []byte {
	t.Helper()

	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}

	return raw
}

func TestVerifyRejectsAnUnknownKid(t *testing.T) {
	key := newTestKey(t)
	other := newTestKey(t)
	now := issuedAt

	_, err := newVerifier(&now, other.cloudKey()).Verify(sign(t, key, validClaims(key)))
	if !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("err = %v, want ErrUnknownKey", err)
	}

	_, err = newVerifier(&now).Verify(sign(t, key, validClaims(key)))
	if !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("no keys: err = %v, want ErrUnknownKey", err)
	}
}

func TestVerifyTreatsAKeyOfTheWrongLengthAsUnknown(t *testing.T) {
	key := newTestKey(t)
	now := issuedAt

	broken := []state.CloudKey{
		{Kid: key.kid, Pub: base64.RawURLEncoding.EncodeToString(key.pub[:31])},
		{Kid: key.kid, Pub: "not base64url!"},
	}

	for _, cloudKey := range broken {
		_, err := newVerifier(&now, cloudKey).Verify(sign(t, key, validClaims(key)))
		if !errors.Is(err, ErrUnknownKey) {
			t.Fatalf("pub %q: err = %v, want ErrUnknownKey", cloudKey.Pub, err)
		}
	}
}

func TestVerifyRejectsAGrantForAnotherWorker(t *testing.T) {
	key := newTestKey(t)
	now := issuedAt
	claims := validClaims(key)
	claims.Wid = "0b6e9c2a-1111-4222-8333-444455556666"

	_, err := newVerifier(&now, key.cloudKey()).Verify(sign(t, key, claims))
	if !errors.Is(err, ErrWorker) {
		t.Fatalf("err = %v, want ErrWorker", err)
	}
}

func TestVerifyAppliesThirtySecondsOfSlackToExpAndIat(t *testing.T) {
	key := newTestKey(t)
	claims := validClaims(key)
	exp := time.Unix(claims.EXP, 0)

	cases := []struct {
		name string
		now  time.Time
		want error
	}{
		{"at exp", exp, nil},
		{"within slack after exp", exp.Add(30 * time.Second), nil},
		{"past slack after exp", exp.Add(31 * time.Second), ErrExpired},
		{"within slack before iat", issuedAt.Add(-30 * time.Second), nil},
		{"past slack before iat", issuedAt.Add(-31 * time.Second), ErrExpired},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := tc.now

			_, err := newVerifier(&now, key.cloudKey()).Verify(sign(t, key, claims))
			if !errors.Is(err, tc.want) || (tc.want == nil && err != nil) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestVerifyAcceptsAJTIOnlyOnce(t *testing.T) {
	key := newTestKey(t)
	now := issuedAt
	verifier := newVerifier(&now, key.cloudKey())
	raw := sign(t, key, validClaims(key))

	if _, err := verifier.Verify(raw); err != nil {
		t.Fatalf("first Verify: %v", err)
	}

	if _, err := verifier.Verify(raw); !errors.Is(err, ErrReplay) {
		t.Fatalf("second Verify: err = %v, want ErrReplay", err)
	}

	resigned := validClaims(key)
	resigned.Item = 7

	if _, err := verifier.Verify(sign(t, key, resigned)); !errors.Is(err, ErrReplay) {
		t.Fatalf("same jti in a fresh grant: err = %v, want ErrReplay", err)
	}
}

func TestVerifyDoesNotSpendTheJTIOfARejectedGrant(t *testing.T) {
	key := newTestKey(t)
	attacker := newTestKey(t)
	now := issuedAt
	verifier := newVerifier(&now, key.cloudKey())

	if _, err := verifier.Verify(sign(t, attacker, validClaims(key))); !errors.Is(err, ErrSignature) {
		t.Fatalf("forged Verify: err = %v, want ErrSignature", err)
	}

	if _, err := verifier.Verify(sign(t, key, validClaims(key))); err != nil {
		t.Fatalf("a forgery must not burn the genuine jti: %v", err)
	}
}

func TestVerifyPrunesSpentJTIsOnceTheirGrantExpired(t *testing.T) {
	key := newTestKey(t)
	now := issuedAt
	verifier := newVerifier(&now, key.cloudKey())

	first := validClaims(key)
	if _, err := verifier.Verify(sign(t, key, first)); err != nil {
		t.Fatalf("Verify: %v", err)
	}

	now = time.Unix(first.EXP, 0).Add(time.Hour)
	later := validClaims(key)
	later.JTI = "a3d1e5c7-0000-4000-8000-000000000001"
	later.IAT = now.Unix()
	later.EXP = now.Unix() + 60

	if _, err := verifier.Verify(sign(t, key, later)); err != nil {
		t.Fatalf("Verify: %v", err)
	}

	if spent := verifier.spentCount(); spent != 1 {
		t.Fatalf("spent jti set holds %d entries, want 1 after pruning", spent)
	}
}

func TestVerifyRejectsMalformedGrants(t *testing.T) {
	key := newTestKey(t)
	now := issuedAt

	withClaims := func(edit func(*Claims)) string {
		claims := validClaims(key)
		edit(&claims)

		return sign(t, key, claims)
	}

	valid := sign(t, key, validClaims(key))

	cases := map[string]string{
		"empty":             "",
		"one segment":       strings.SplitN(valid, ".", 2)[0],
		"three segments":    valid + ".x",
		"payload not json":  signPayload(key, []byte("not json")),
		"payload not b64":   "***." + strings.SplitN(valid, ".", 2)[1],
		"wid not a string":  signPayload(key, []byte(`{"v":1,"kid":"`+key.kid+`","wid":7,"kind":"file"}`)),
		"version 2":         withClaims(func(c *Claims) { c.V = 2 }),
		"kind dir":          withClaims(func(c *Claims) { c.Kind = "dir" }),
		"no jti":            withClaims(func(c *Claims) { c.JTI = "" }),
		"no path_hash":      withClaims(func(c *Claims) { c.PathHash = "" }),
		"no folder":         withClaims(func(c *Claims) { c.Folder = "" }),
		"exp before iat":    withClaims(func(c *Claims) { c.EXP = c.IAT - 1 }),
		"trailing json":     signPayload(key, append(mustJSON(t, validClaims(key)), []byte(`{}`)...)),
		"padded payload":    base64.URLEncoding.EncodeToString([]byte("{}")) + ".AA",
		"standard alphabet": "+/+/." + strings.SplitN(valid, ".", 2)[1],
	}

	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := newVerifier(&now, key.cloudKey()).Verify(raw)
			if !errors.Is(err, ErrMalformed) {
				t.Fatalf("err = %v, want ErrMalformed", err)
			}
		})
	}
}

func mustJSON(t *testing.T, claims Claims) []byte {
	t.Helper()

	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}

	return payload
}

// TestVerifyAcceptsTheGrantSignedByPHPSodium pins the cross-language
// contract: the backend signs with sodium_crypto_sign_detached, the worker
// verifies with crypto/ed25519, over the same base64url payload segment.
func TestVerifyAcceptsTheGrantSignedByPHPSodium(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "contract", "worker-cloud", "grant-vector.json"))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}

	var vector struct {
		Pub         string `json:"pub"`
		Kid         string `json:"kid"`
		PayloadJSON string `json:"payload_json"`
		Grant       string `json:"grant"`
	}

	if err := json.Unmarshal(raw, &vector); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}

	pub := mustDecode(t, vector.Pub)
	sum := sha256.Sum256(pub)

	if kid := hex.EncodeToString(sum[:])[:16]; kid != vector.Kid {
		t.Fatalf("kid = %s, want sha256 prefix %s", vector.Kid, kid)
	}

	var want Claims
	if err := json.Unmarshal([]byte(vector.PayloadJSON), &want); err != nil {
		t.Fatalf("Unmarshal payload: %v", err)
	}

	segment, _, _ := strings.Cut(vector.Grant, ".")
	if string(mustDecode(t, segment)) != vector.PayloadJSON {
		t.Fatal("grant payload segment does not encode payload_json")
	}

	now := time.Unix(want.IAT, 0)
	verifier := NewVerifier(
		want.Wid,
		func() []state.CloudKey { return []state.CloudKey{{Kid: vector.Kid, Pub: vector.Pub}} },
		func() time.Time { return now },
	)

	got, err := verifier.Verify(vector.Grant)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}

	if !reflect.DeepEqual(got, want) {
		t.Fatalf("claims = %+v, want %+v", got, want)
	}
}
