package grant

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

// validPlayJSON is the play claim of the contract example, as the backend
// writes it.
const validPlayJSON = `{"mode":"transcode","segment":"ts",` +
	`"video":{"codec":"h264","height":720,"kbps":3600},` +
	`"audio":{"index":1,"codec":"aac","channels":2,"kbps":192},` +
	`"subs":[3]}`

func validPlay() Play {
	return Play{
		Mode:    ModeTranscode,
		Segment: SegmentTS,
		Video: PlayVideo{
			Codec:  VideoH264,
			Height: 720,
			Kbps:   3600,
		},
		Audio: PlayAudio{
			Index:    1,
			Codec:    AudioAAC,
			Channels: 2,
			Kbps:     192,
		},
		Subs: []int{
			3,
		},
	}
}

func streamClaims(k testKey, play *Play) Claims {
	claims := validClaims(k)
	claims.Kind = KindStream
	claims.Play = play

	return claims
}

// streamPayload is a stream grant payload with playJSON spliced in verbatim,
// so a test can send JSON that no Play value marshals to.
func streamPayload(t *testing.T, k testKey, playJSON string) []byte {
	t.Helper()

	payload := mustJSON(t, streamClaims(k, nil))

	return []byte(strings.TrimSuffix(string(payload), "}") + `,"play":` + playJSON + `}`)
}

func TestVerifyAcceptsAStreamGrantAndReturnsItsPlay(t *testing.T) {
	key := newTestKey(t)
	now := issuedAt

	got, err := newVerifier(&now, key.cloudKey()).Verify(signPayload(key, streamPayload(t, key, validPlayJSON)))
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}

	if got.Kind != KindStream {
		t.Fatalf("kind = %q, want %q", got.Kind, KindStream)
	}

	if want := validPlay(); got.Play == nil || !reflect.DeepEqual(*got.Play, want) {
		t.Fatalf("play = %+v, want %+v", got.Play, want)
	}
}

func TestVerifyAcceptsEveryValidPlayShape(t *testing.T) {
	key := newTestKey(t)
	now := issuedAt

	cases := map[string]func(*Play){
		"contract example": func(*Play) {},
		"direct with copies": func(p *Play) {
			p.Mode = ModeDirect
			p.Video = PlayVideo{Codec: VideoCopy}
			p.Audio = PlayAudio{Codec: AudioCopy}
			p.Subs = nil
		},
		"remux to fmp4 with aac": func(p *Play) {
			p.Mode = ModeRemux
			p.Segment = SegmentFMP4
			p.Video = PlayVideo{Codec: VideoCopy}
		},
		"hevc at the bounds": func(p *Play) {
			p.Video = PlayVideo{Codec: VideoHEVC, Height: 4320, Kbps: 200000}
			p.Audio = PlayAudio{Index: 63, Codec: AudioAAC, Channels: 8, Kbps: 200000}
		},
		"sixteen subs": func(p *Play) {
			p.Subs = make([]int, 16)
			p.Subs[15] = 63
		},
	}

	for name, edit := range cases {
		t.Run(name, func(t *testing.T) {
			play := validPlay()
			edit(&play)

			got, err := newVerifier(&now, key.cloudKey()).Verify(sign(t, key, streamClaims(key, &play)))
			if err != nil {
				t.Fatalf("Verify: %v", err)
			}

			if !reflect.DeepEqual(*got.Play, play) {
				t.Fatalf("play = %+v, want %+v", *got.Play, play)
			}
		})
	}
}

func TestVerifyRejectsAStreamGrantWithAnInvalidPlay(t *testing.T) {
	key := newTestKey(t)
	now := issuedAt

	edited := func(edit func(*Play)) string {
		play := validPlay()
		edit(&play)

		return sign(t, key, streamClaims(key, &play))
	}

	cases := map[string]string{
		"no play":              sign(t, key, streamClaims(key, nil)),
		"play null":            signPayload(key, streamPayload(t, key, `null`)),
		"play an array":        signPayload(key, streamPayload(t, key, `[]`)),
		"play empty":           signPayload(key, streamPayload(t, key, `{}`)),
		"height a string":      signPayload(key, streamPayload(t, key, strings.Replace(validPlayJSON, `720`, `"720"`, 1))),
		"height a fraction":    signPayload(key, streamPayload(t, key, strings.Replace(validPlayJSON, `720`, `720.5`, 1))),
		"subs not a list":      signPayload(key, streamPayload(t, key, strings.Replace(validPlayJSON, `[3]`, `3`, 1))),
		"mode x":               edited(func(p *Play) { p.Mode = "x" }),
		"mode empty":           edited(func(p *Play) { p.Mode = "" }),
		"mode upper case":      edited(func(p *Play) { p.Mode = "TRANSCODE" }),
		"segment mp4":          edited(func(p *Play) { p.Segment = "mp4" }),
		"video codec vp9":      edited(func(p *Play) { p.Video.Codec = "vp9" }),
		"video codec missing":  edited(func(p *Play) { p.Video.Codec = "" }),
		"audio codec ac3":      edited(func(p *Play) { p.Audio.Codec = "ac3" }),
		"height 99999":         edited(func(p *Play) { p.Video.Height = 99999 }),
		"height negative":      edited(func(p *Play) { p.Video.Height = -1 }),
		"video kbps over cap":  edited(func(p *Play) { p.Video.Kbps = 200001 }),
		"video kbps negative":  edited(func(p *Play) { p.Video.Kbps = -1 }),
		"video copy height":    edited(func(p *Play) { p.Video = PlayVideo{Codec: VideoCopy, Height: 720} }),
		"video copy kbps":      edited(func(p *Play) { p.Video = PlayVideo{Codec: VideoCopy, Kbps: 3600} }),
		"audio copy kbps":      edited(func(p *Play) { p.Audio = PlayAudio{Codec: AudioCopy, Kbps: 192} }),
		"audio kbps over cap":  edited(func(p *Play) { p.Audio.Kbps = 200001 }),
		"channels 9":           edited(func(p *Play) { p.Audio.Channels = 9 }),
		"channels negative":    edited(func(p *Play) { p.Audio.Channels = -1 }),
		"audio index 64":       edited(func(p *Play) { p.Audio.Index = 64 }),
		"audio index negative": edited(func(p *Play) { p.Audio.Index = -1 }),
		"seventeen subs":       edited(func(p *Play) { p.Subs = make([]int, 17) }),
		"sub index 64":         edited(func(p *Play) { p.Subs = []int{64} }),
		"sub index negative":   edited(func(p *Play) { p.Subs = []int{-1} }),
	}

	fileWithPlay := validClaims(key)
	play := validPlay()
	fileWithPlay.Play = &play
	cases["file grant with play"] = sign(t, key, fileWithPlay)

	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := newVerifier(&now, key.cloudKey()).Verify(raw)
			if !errors.Is(err, ErrMalformed) {
				t.Fatalf("err = %v, want ErrMalformed", err)
			}
		})
	}
}

func TestVerifyRejectsASignatureOverAModifiedPlay(t *testing.T) {
	key := newTestKey(t)
	now := issuedAt

	_, sig, _ := strings.Cut(signPayload(key, streamPayload(t, key, validPlayJSON)), ".")

	upscaled := strings.Replace(validPlayJSON, `"height":720`, `"height":2160`, 1)
	segment, _, _ := strings.Cut(signPayload(key, streamPayload(t, key, upscaled)), ".")

	_, err := newVerifier(&now, key.cloudKey()).Verify(segment + "." + sig)
	if !errors.Is(err, ErrSignature) {
		t.Fatalf("err = %v, want ErrSignature", err)
	}
}

func TestVerifyAcceptsAStreamJTIOnlyOnce(t *testing.T) {
	key := newTestKey(t)
	now := issuedAt
	verifier := newVerifier(&now, key.cloudKey())
	play := validPlay()
	raw := sign(t, key, streamClaims(key, &play))

	if _, err := verifier.Verify(raw); err != nil {
		t.Fatalf("first Verify: %v", err)
	}

	if _, err := verifier.Verify(raw); !errors.Is(err, ErrReplay) {
		t.Fatalf("second Verify: err = %v, want ErrReplay", err)
	}

	if _, err := verifier.Verify(sign(t, key, validClaims(key))); !errors.Is(err, ErrReplay) {
		t.Fatalf("same jti in a file grant: err = %v, want ErrReplay", err)
	}
}

func TestVerifyDoesNotSpendTheJTIOfAStreamGrantWithAnInvalidPlay(t *testing.T) {
	key := newTestKey(t)
	now := issuedAt
	verifier := newVerifier(&now, key.cloudKey())

	bad := validPlay()
	bad.Video.Height = 99999

	if _, err := verifier.Verify(sign(t, key, streamClaims(key, &bad))); !errors.Is(err, ErrMalformed) {
		t.Fatalf("invalid play: err = %v, want ErrMalformed", err)
	}

	good := validPlay()
	if _, err := verifier.Verify(sign(t, key, streamClaims(key, &good))); err != nil {
		t.Fatalf("a rejected play must not burn the jti: %v", err)
	}
}
