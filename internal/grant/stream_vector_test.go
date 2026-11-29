package grant

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/watchools/worker/internal/state"
)

// TestVerifyAcceptsTheStreamGrantSignedByPHPSodium pins the play claim
// across languages: the backend's PlaybackDecision shape, signed with
// sodium, decodes into the Play the HLS session runs on.
func TestVerifyAcceptsTheStreamGrantSignedByPHPSodium(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "contract", "worker-cloud", "stream-grant-vector.json"))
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

	var payload Claims
	if err := json.Unmarshal([]byte(vector.PayloadJSON), &payload); err != nil {
		t.Fatalf("Unmarshal payload: %v", err)
	}

	now := time.Unix(payload.IAT, 0)
	verifier := NewVerifier(
		payload.Wid,
		func() []state.CloudKey { return []state.CloudKey{{Kid: vector.Kid, Pub: vector.Pub}} },
		func() time.Time { return now },
	)

	got, err := verifier.Verify(vector.Grant)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}

	if got.Kind != KindStream {
		t.Fatalf("kind = %q, want %q", got.Kind, KindStream)
	}

	want := &Play{
		Mode:    ModeTranscode,
		Segment: SegmentFMP4,
		Video:   PlayVideo{Codec: VideoHEVC, Height: 1080, Kbps: 9000},
		Audio:   PlayAudio{Index: 1, Codec: AudioAAC, Channels: 2, Kbps: 192},
		Subs:    []int{3},
	}

	if !reflect.DeepEqual(got.Play, want) {
		t.Fatalf("play = %+v, want %+v", got.Play, want)
	}
}
