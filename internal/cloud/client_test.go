package cloud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/watchools/worker/internal/scan"
	"github.com/watchools/worker/internal/version"
)

const (
	deviceCode  = "JjpNvkFIj7hyFLADIznbufDI2hTBbfzxMIS_PCVS7KU"
	workerToken = "GnZ0607njffhrEOak8P6jjyUV4TU3sn9jjARc4svHWI"
)

// recorded is one request the fake cloud received.
type recorded struct {
	method string
	path   string
	auth   string
	body   map[string]any
}

// fakeCloud answers each request with the next canned reply for its path.
type fakeCloud struct {
	t *testing.T

	mu       sync.Mutex
	requests []recorded
	replies  map[string][]reply
}

type reply struct {
	status int
	body   string
}

func newFakeCloud(t *testing.T) (*fakeCloud, *Client) {
	t.Helper()

	fake := &fakeCloud{t: t, replies: map[string][]reply{}}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)

	client := &Client{
		BaseURL: server.URL + "/api/v1",
		HTTP: &http.Client{
			Timeout: 5 * time.Second,
		},
		Token: func() string {
			return workerToken
		},
	}

	return fake, client
}

func (f *fakeCloud) on(path string, status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.replies[path] = append(f.replies[path], reply{status: status, body: body})
}

func (f *fakeCloud) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)

	var body map[string]any
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &body); err != nil {
			f.t.Errorf("request body is not JSON: %v", err)
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	f.requests = append(f.requests, recorded{
		method: r.Method,
		path:   r.URL.Path,
		auth:   r.Header.Get("Authorization"),
		body:   body,
	})

	queue := f.replies[r.URL.Path]
	if len(queue) == 0 {
		f.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)

		return
	}

	next := queue[0]
	if len(queue) > 1 {
		f.replies[r.URL.Path] = queue[1:]
	}

	if next.body != "" {
		w.Header().Set("Content-Type", "application/json")
	}

	w.WriteHeader(next.status)
	_, _ = io.WriteString(w, next.body)
}

func (f *fakeCloud) received() []recorded {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]recorded{}, f.requests...)
}

// recordWaits returns a wait func that never sleeps and the durations it saw.
func recordWaits() (func(context.Context, time.Duration) error, *[]time.Duration) {
	waits := &[]time.Duration{}

	return func(ctx context.Context, d time.Duration) error {
		*waits = append(*waits, d)

		return ctx.Err()
	}, waits
}

func TestPairStartSendsIdentityWithoutBearer(t *testing.T) {
	fake, client := newFakeCloud(t)
	fake.on("/api/v1/worker/pair/start", 200, `{"device_code":"`+deviceCode+
		`","user_code":"WDXK-4M7P","expires_in":900,"interval":5}`)

	start, err := client.PairStart(context.Background(), "Living room Mac", nil)
	if err != nil {
		t.Fatalf("PairStart: %v", err)
	}

	if start.DeviceCode != deviceCode || start.UserCode != "WDXK-4M7P" || start.ExpiresIn != 900 || start.Interval != 5 {
		t.Fatalf("PairStart = %+v", start)
	}

	got := fake.received()[0]
	if got.method != http.MethodPost || got.auth != "" {
		t.Fatalf("request = %s auth %q, want POST without Authorization", got.method, got.auth)
	}

	platform, _ := got.body["platform"].(map[string]any)
	if got.body["protocol"] != float64(version.Protocol) ||
		got.body["name"] != "Living room Mac" ||
		got.body["version"] != version.Version ||
		platform["os"] != runtime.GOOS ||
		platform["arch"] != runtime.GOARCH {
		t.Fatalf("body = %v", got.body)
	}

	if _, sent := got.body["lan"]; sent {
		t.Fatalf("body = %v, want no lan key without LAN URLs", got.body)
	}
}

func TestPairStartSendsTheLANURLs(t *testing.T) {
	fake, client := newFakeCloud(t)
	fake.on("/api/v1/worker/pair/start", 200, `{"device_code":"`+deviceCode+
		`","user_code":"WDXK-4M7P","expires_in":900,"interval":5}`)

	lan := []string{
		"http://192.168.1.20:8737",
		"http://[fe80::1]:8737",
	}

	if _, err := client.PairStart(context.Background(), "nas", lan); err != nil {
		t.Fatalf("PairStart: %v", err)
	}

	if got := fake.received()[0].body["lan"]; fmt.Sprint(got) != fmt.Sprint(lan) {
		t.Fatalf("lan = %v, want %v", got, lan)
	}
}

func TestPairStartTooOldProtocolIsErrProtocol(t *testing.T) {
	fake, client := newFakeCloud(t)
	fake.on("/api/v1/worker/pair/start", 426, `{"error":"protocol_too_old","required_protocol":3}`)

	_, err := client.PairStart(context.Background(), "nas", nil)

	var protocolErr *ProtocolError
	if !errors.Is(err, ErrProtocol) || !errors.As(err, &protocolErr) || protocolErr.Required != 3 {
		t.Fatalf("err = %v, want ErrProtocol requiring 3", err)
	}
}

func TestPairTokenTypedErrorsKeepTheDeviceCodeOut(t *testing.T) {
	cases := []struct {
		code string
		want error
	}{
		{"authorization_pending", ErrAuthorizationPending},
		{"slow_down", ErrSlowDown},
		{"expired_token", ErrExpiredToken},
		{"access_denied", ErrAccessDenied},
	}

	for _, tc := range cases {
		t.Run(tc.code, func(t *testing.T) {
			fake, client := newFakeCloud(t)
			fake.on("/api/v1/worker/pair/token", 400, `{"error":"`+tc.code+`","interval":10}`)

			_, err := client.PairToken(context.Background(), deviceCode)

			var pairErr *PairError
			if !errors.Is(err, tc.want) || !errors.As(err, &pairErr) || pairErr.Interval != 10 {
				t.Fatalf("err = %v, want %v with interval 10", err, tc.want)
			}

			if strings.Contains(err.Error(), deviceCode) {
				t.Fatalf("error %q carries the device code", err)
			}

			got := fake.received()[0]
			if got.auth != "" || got.body["device_code"] != deviceCode {
				t.Fatalf("request auth %q body %v", got.auth, got.body)
			}
		})
	}
}

func TestPairTokenDecodesThePairing(t *testing.T) {
	fake, client := newFakeCloud(t)
	fake.on("/api/v1/worker/pair/token", 200, `{"worker_id":"9d2f6c1e-4b7a-4c55-9e0d-2a8b3f71c6d4","token":"`+
		workerToken+`","cloud_keys":[{"kid":"e1b1a5f9e8f9e14f","pub":"DcPT"}],"server_time":1795900000,"poll_after":10}`)

	pairing, err := client.PairToken(context.Background(), deviceCode)
	if err != nil {
		t.Fatalf("PairToken: %v", err)
	}

	if pairing.WorkerID != "9d2f6c1e-4b7a-4c55-9e0d-2a8b3f71c6d4" ||
		pairing.Token != workerToken ||
		len(pairing.CloudKeys) != 1 ||
		pairing.CloudKeys[0].Kid != "e1b1a5f9e8f9e14f" ||
		pairing.ServerTime != 1795900000 ||
		pairing.PollAfter != 10 {
		t.Fatalf("pairing = %+v", pairing)
	}
}

func TestAwaitTokenHonoursIntervalAndSlowDown(t *testing.T) {
	fake, client := newFakeCloud(t)
	fake.on("/api/v1/worker/pair/token", 400, `{"error":"authorization_pending","interval":5}`)
	fake.on("/api/v1/worker/pair/token", 400, `{"error":"slow_down","interval":10}`)
	fake.on("/api/v1/worker/pair/token", 400, `{"error":"slow_down"}`)
	fake.on("/api/v1/worker/pair/token", 200, `{"worker_id":"w","token":"`+workerToken+
		`","cloud_keys":[],"server_time":1,"poll_after":10}`)

	wait, waits := recordWaits()
	start := PairStart{DeviceCode: deviceCode, UserCode: "WDXK-4M7P", ExpiresIn: 900, Interval: 5}

	pairing, err := client.AwaitToken(context.Background(), start, wait)
	if err != nil {
		t.Fatalf("AwaitToken: %v", err)
	}

	if pairing.Token != workerToken {
		t.Fatalf("token not decoded")
	}

	want := []time.Duration{
		5 * time.Second,
		5 * time.Second,
		10 * time.Second,
		15 * time.Second,
	}
	if fmt.Sprint(*waits) != fmt.Sprint(want) {
		t.Fatalf("waits = %v, want %v", *waits, want)
	}
}

func TestAwaitTokenStopsOnExpiredAndDenied(t *testing.T) {
	for _, tc := range []struct {
		code string
		want error
	}{
		{"expired_token", ErrExpiredToken},
		{"access_denied", ErrAccessDenied},
	} {
		t.Run(tc.code, func(t *testing.T) {
			fake, client := newFakeCloud(t)
			fake.on("/api/v1/worker/pair/token", 400, `{"error":"`+tc.code+`","interval":5}`)

			wait, waits := recordWaits()
			start := PairStart{DeviceCode: deviceCode, ExpiresIn: 900, Interval: 5}

			_, err := client.AwaitToken(context.Background(), start, wait)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}

			if len(*waits) != 1 || len(fake.received()) != 1 {
				t.Fatalf("waits %v, requests %d: want one exchange", *waits, len(fake.received()))
			}
		})
	}
}

func TestAwaitTokenRetriesAFailedExchange(t *testing.T) {
	fake, client := newFakeCloud(t)
	fake.on("/api/v1/worker/pair/token", 502, ``)
	fake.on("/api/v1/worker/pair/token", 200,
		`{"worker_id":"w","token":"t","cloud_keys":[],"server_time":1,"poll_after":10}`)

	wait, _ := recordWaits()
	start := PairStart{DeviceCode: deviceCode, ExpiresIn: 900, Interval: 5}

	if _, err := client.AwaitToken(context.Background(), start, wait); err != nil {
		t.Fatalf("AwaitToken: %v", err)
	}

	if len(fake.received()) != 2 {
		t.Fatalf("requests = %d, want 2", len(fake.received()))
	}
}

func TestPollSendsBearerAndDecodesCommands(t *testing.T) {
	fake, client := newFakeCloud(t)
	fake.on("/api/v1/worker/poll", 200, `{"commands":[{"id":"c1","type":"scan","payload":{"folder_id":"f1"}}],`+
		`"cloud_keys":[{"kid":"k","pub":"p"}],"server_time":1795900010,"poll_after":10}`)

	resp, err := client.Poll(context.Background(), PollRequest{
		Endpoints: []Endpoint{
			{Transport: TransportLAN, URL: "http://192.168.1.20:8737"},
		},
	})
	if err != nil {
		t.Fatalf("Poll: %v", err)
	}

	if len(resp.Commands) != 1 || resp.Commands[0].ID != "c1" || resp.Commands[0].Type != "scan" ||
		string(resp.Commands[0].Payload) != `{"folder_id":"f1"}` ||
		resp.ServerTime != 1795900010 || resp.PollAfter != 10 || len(resp.CloudKeys) != 1 {
		t.Fatalf("poll = %+v", resp)
	}

	got := fake.received()[0]
	if got.auth != "Bearer "+workerToken {
		t.Fatalf("auth = %q", got.auth)
	}

	endpoints, _ := got.body["endpoints"].([]any)
	first, _ := endpoints[0].(map[string]any)
	if got.body["protocol"] != float64(version.Protocol) || got.body["version"] != version.Version ||
		first["transport"] != "lan" || first["url"] != "http://192.168.1.20:8737" {
		t.Fatalf("body = %v", got.body)
	}

	if _, ok := got.body["capability"]; !ok {
		t.Fatalf("body = %v, want a capability key", got.body)
	}
}

func TestPollSendsTheListenPortAndDecodesATunnel(t *testing.T) {
	fake, client := newFakeCloud(t)
	fake.on("/api/v1/worker/poll", 200, `{"commands":[],"cloud_keys":[],"server_time":1795900010,"poll_after":10,`+
		`"tunnel":{"token":"tunnel-token-secret","hostname":"w-0123456789abcdef.watchools.com"}}`)
	fake.on("/api/v1/worker/poll", 200, `{"commands":[],"cloud_keys":[],"server_time":1795900020,"poll_after":10}`)

	withTunnel, err := client.Poll(context.Background(), PollRequest{
		ListenPort: 8737,
		Endpoints: []Endpoint{
			{Transport: TransportLAN, URL: "http://192.168.1.20:8737"},
			{Transport: TransportRemote, URL: "https://w-0123456789abcdef.watchools.com"},
		},
	})
	if err != nil {
		t.Fatalf("Poll: %v", err)
	}

	if withTunnel.Tunnel == nil || withTunnel.Tunnel.Token != "tunnel-token-secret" ||
		withTunnel.Tunnel.Hostname != "w-0123456789abcdef.watchools.com" {
		t.Fatalf("tunnel = %+v", withTunnel.Tunnel)
	}

	without, err := client.Poll(context.Background(), PollRequest{ListenPort: 8737})
	if err != nil || without.Tunnel != nil {
		t.Fatalf("poll without a tunnel = %+v, %v; want a nil tunnel", without, err)
	}

	got := fake.received()[0]
	endpoints, _ := got.body["endpoints"].([]any)
	remote, _ := endpoints[1].(map[string]any)

	if got.body["listen_port"] != float64(8737) || remote["transport"] != "remote" ||
		remote["url"] != "https://w-0123456789abcdef.watchools.com" {
		t.Fatalf("body = %v", got.body)
	}
}

func TestPollTypedFailures(t *testing.T) {
	fake, client := newFakeCloud(t)
	fake.on("/api/v1/worker/poll", 401, `{"message":"Unauthenticated."}`)
	fake.on("/api/v1/worker/poll", 426, `{"error":"protocol_too_old","required_protocol":2}`)
	fake.on("/api/v1/worker/poll", 503, `{"message":"down"}`)

	if _, err := client.Poll(context.Background(), PollRequest{}); !errors.Is(err, ErrUnpaired) {
		t.Fatalf("401: err = %v, want ErrUnpaired", err)
	}

	_, err := client.Poll(context.Background(), PollRequest{})

	var protocolErr *ProtocolError
	if !errors.As(err, &protocolErr) || protocolErr.Required != 2 || !errors.Is(err, ErrProtocol) {
		t.Fatalf("426: err = %v, want ProtocolError requiring 2", err)
	}

	_, err = client.Poll(context.Background(), PollRequest{})
	if err == nil || errors.Is(err, ErrUnpaired) || errors.Is(err, ErrProtocol) {
		t.Fatalf("503: err = %v, want a plain transient error", err)
	}

	if strings.Contains(err.Error(), workerToken) {
		t.Fatalf("error %q carries the token", err)
	}
}

func TestAckPostsStatusAndOmitsAnEmptyDetail(t *testing.T) {
	fake, client := newFakeCloud(t)
	fake.on("/api/v1/worker/commands/c-1/ack", 204, ``)
	fake.on("/api/v1/worker/commands/c-2/ack", 204, ``)

	detail := "path /etc is outside every configured root"
	if err := client.Ack(context.Background(), "c-1", AckFailed, detail); err != nil {
		t.Fatalf("Ack failed: %v", err)
	}

	if err := client.Ack(context.Background(), "c-2", AckDone, ""); err != nil {
		t.Fatalf("Ack done: %v", err)
	}

	got := fake.received()
	if got[0].auth != "Bearer "+workerToken || got[0].body["status"] != "failed" ||
		got[0].body["detail"] != "path /etc is outside every configured root" {
		t.Fatalf("first ack = %+v", got[0])
	}

	if _, has := got[1].body["detail"]; has || got[1].body["status"] != "done" {
		t.Fatalf("second ack body = %v", got[1].body)
	}
}

func TestUploadIndexBatchesFiveHundredWithOneScanID(t *testing.T) {
	fake, client := newFakeCloud(t)
	for range 3 {
		fake.on("/api/v1/worker/index", 200, `{"items":[]}`)
	}

	items := make([]scan.Item, 1001)
	for i := range items {
		items[i] = scan.Item{PathHash: fmt.Sprintf("%064d", i), RelPath: fmt.Sprintf("m/%d.mkv", i), Size: 1, MTime: 2}
	}

	if err := client.UploadIndex(context.Background(), "f1", "s1", items); err != nil {
		t.Fatalf("UploadIndex: %v", err)
	}

	got := fake.received()
	if len(got) != 3 {
		t.Fatalf("requests = %d, want 3", len(got))
	}

	sizes := []int{500, 500, 1}
	for i, request := range got {
		batch, _ := request.body["items"].([]any)
		wantDone := i == 2

		if len(batch) != sizes[i] || request.body["done"] != wantDone ||
			request.body["scan_id"] != "s1" || request.body["folder_id"] != "f1" ||
			request.auth != "Bearer "+workerToken {
			t.Fatalf("batch %d: %d items, done %v, body keys %v", i, len(batch), request.body["done"], request.body["scan_id"])
		}
	}
}

func TestUploadIndexOfAnEmptyFolderSendsOneDoneBatch(t *testing.T) {
	fake, client := newFakeCloud(t)
	fake.on("/api/v1/worker/index", 200, `{"items":[]}`)

	if err := client.UploadIndex(context.Background(), "f1", "s1", nil); err != nil {
		t.Fatalf("UploadIndex: %v", err)
	}

	got := fake.received()
	batch, isList := got[0].body["items"].([]any)
	if len(got) != 1 || !isList || len(batch) != 0 || got[0].body["done"] != true {
		t.Fatalf("requests = %+v", got)
	}
}

func TestUploadIndexMapsFactsToTheWireShape(t *testing.T) {
	fake, client := newFakeCloud(t)
	fake.on("/api/v1/worker/index", 200, `{"items":[]}`)

	items := []scan.Item{
		{
			PathHash: "aa",
			RelPath:  "Heat.mkv",
			RawRel:   "Heat.mkv",
			Size:     8421376000,
			MTime:    1790000000,
			Facts: &scan.Facts{
				Duration:    10200.5,
				Container:   "matroska,webm",
				VideoCodec:  "hevc",
				AudioCodecs: []string{"eac3", "aac"},
				Width:       1920,
				Height:      800,

				Bitrate:      6604800,
				VideoProfile: "Main 10",
				BitDepth:     10,
				VideoRange:   scan.RangeHDR10,
				FrameRate:    23.976,
				AudioStreams: []scan.AudioStream{
					{Index: 1, Codec: "eac3", Channels: 6, Language: "eng", Default: true},
					{Index: 2, Codec: "aac", Channels: 2},
				},
				SubtitleStreams: []scan.SubtitleStream{
					{Index: 3, Codec: "hdmv_pgs_subtitle", Language: "tur", Forced: true},
				},
			},
		},
		{PathHash: "bb", RelPath: "Arrival.mp4", RawRel: "Arrival.mp4", Size: 3150000000, MTime: 1789000000},
	}

	if err := client.UploadIndex(context.Background(), "f1", "s1", items); err != nil {
		t.Fatalf("UploadIndex: %v", err)
	}

	batch, _ := fake.received()[0].body["items"].([]any)
	full, _ := batch[0].(map[string]any)
	bare, _ := batch[1].(map[string]any)

	if full["path_hash"] != "aa" || full["rel_path"] != "Heat.mkv" || full["size"] != float64(8421376000) ||
		full["mtime"] != float64(1790000000) || full["duration"] != 10200.5 || full["container"] != "matroska" ||
		full["video_codec"] != "hevc" || fmt.Sprint(full["audio_codecs"]) != "[eac3 aac]" ||
		full["width"] != float64(1920) || full["height"] != float64(800) {
		t.Fatalf("item with facts = %v", full)
	}

	if full["bitrate"] != float64(6604800) || full["video_profile"] != "Main 10" || full["bit_depth"] != float64(10) ||
		full["video_range"] != "hdr10" || full["frame_rate"] != 23.976 {
		t.Fatalf("extended video facts = %v", full)
	}

	audio, _ := full["audio_streams"].([]any)
	first, _ := audio[0].(map[string]any)
	second, _ := audio[1].(map[string]any)

	if len(audio) != 2 || first["index"] != float64(1) || first["codec"] != "eac3" || first["channels"] != float64(6) ||
		first["language"] != "eng" || first["default"] != true || second["default"] != false {
		t.Fatalf("audio_streams = %v", full["audio_streams"])
	}

	if _, has := second["language"]; has {
		t.Fatalf("an unknown language must be omitted: %v", second)
	}

	subtitles, _ := full["subtitle_streams"].([]any)
	subtitle, _ := subtitles[0].(map[string]any)

	if len(subtitles) != 1 || subtitle["index"] != float64(3) || subtitle["codec"] != "hdmv_pgs_subtitle" ||
		subtitle["language"] != "tur" || subtitle["forced"] != true || subtitle["default"] != false {
		t.Fatalf("subtitle_streams = %v", full["subtitle_streams"])
	}

	for _, key := range []string{
		"duration", "container", "video_codec", "audio_codecs", "width", "height",
		"bitrate", "video_profile", "bit_depth", "video_range", "frame_rate", "audio_streams", "subtitle_streams",
	} {
		if _, has := bare[key]; has {
			t.Fatalf("item without facts carries %q: %v", key, bare)
		}
	}
}

func TestPollDecodesRemoteAccessAndItsAbsence(t *testing.T) {
	fake, client := newFakeCloud(t)
	fake.on("/api/v1/worker/poll", 200, `{"commands":[],"cloud_keys":[],"server_time":1,"poll_after":10,`+
		`"remote_access":false}`)
	fake.on("/api/v1/worker/poll", 200, `{"commands":[],"cloud_keys":[],"server_time":1,"poll_after":10}`)

	off, err := client.Poll(context.Background(), PollRequest{})
	if err != nil || off.RemoteAccess == nil || *off.RemoteAccess {
		t.Fatalf("poll = %+v, %v; want remote_access false", off, err)
	}

	absent, err := client.Poll(context.Background(), PollRequest{})
	if err != nil || absent.RemoteAccess != nil {
		t.Fatalf("poll = %+v, %v; want no remote_access", absent, err)
	}
}

func TestPollDecodesTheWebOriginsAndTheirAbsence(t *testing.T) {
	fake, client := newFakeCloud(t)
	fake.on("/api/v1/worker/poll", 200, `{"commands":[],"cloud_keys":[],"server_time":1,"poll_after":10,`+
		`"web_origins":["https://watchools.com","http://localhost:5173"]}`)
	fake.on("/api/v1/worker/poll", 200, `{"commands":[],"cloud_keys":[],"server_time":1,"poll_after":10}`)

	listed, err := client.Poll(context.Background(), PollRequest{})
	if err != nil || !slices.Equal(listed.WebOrigins, []string{"https://watchools.com", "http://localhost:5173"}) {
		t.Fatalf("poll = %+v, %v; want both web origins", listed, err)
	}

	absent, err := client.Poll(context.Background(), PollRequest{})
	if err != nil || len(absent.WebOrigins) != 0 {
		t.Fatalf("poll = %+v, %v; want no web origins", absent, err)
	}
}

func TestUploadTreePutsTheRootsWithTheBearer(t *testing.T) {
	fake, client := newFakeCloud(t)
	fake.on("/api/v1/worker/tree", 204, ``)

	roots := []TreeRoot{
		{
			Path: "/media/movies",
			Dirs: []string{
				"Action",
				"Action/1990s",
			},
		},
		{
			Path: "/media/empty",
			Dirs: []string{},
		},
	}

	if err := client.UploadTree(context.Background(), roots); err != nil {
		t.Fatalf("UploadTree: %v", err)
	}

	got := fake.received()[0]
	if got.method != http.MethodPut || got.auth != "Bearer "+workerToken {
		t.Fatalf("request = %s auth %q, want PUT with the bearer", got.method, got.auth)
	}

	encoded, _ := json.Marshal(got.body)
	want := `{"roots":[{"dirs":["Action","Action/1990s"],"path":"/media/movies"},{"dirs":[],"path":"/media/empty"}]}`
	if string(encoded) != want {
		t.Fatalf("body = %s, want %s", encoded, want)
	}
}

func TestUploadTreeOnACloudWithoutTheRouteIsErrTreeUnsupported(t *testing.T) {
	fake, client := newFakeCloud(t)
	fake.on("/api/v1/worker/tree", 404, `{"message":"Not Found"}`)
	fake.on("/api/v1/worker/tree", 405, `{"message":"Method Not Allowed"}`)
	fake.on("/api/v1/worker/tree", 500, `{"message":"Server Error"}`)

	for _, status := range []int{404, 405} {
		if err := client.UploadTree(context.Background(), nil); !errors.Is(err, ErrTreeUnsupported) {
			t.Fatalf("%d: err = %v, want ErrTreeUnsupported", status, err)
		}
	}

	err := client.UploadTree(context.Background(), nil)
	if err == nil || errors.Is(err, ErrTreeUnsupported) {
		t.Fatalf("500: err = %v, want a plain transient error", err)
	}
}

func TestUnpairDeletesTheWorkerWithTheBearer(t *testing.T) {
	fake, client := newFakeCloud(t)
	fake.on("/api/v1/worker", 204, ``)

	if err := client.Unpair(context.Background()); err != nil {
		t.Fatalf("Unpair: %v", err)
	}

	got := fake.received()
	if len(got) != 1 || got[0].method != http.MethodDelete || got[0].auth != "Bearer "+workerToken {
		t.Fatalf("requests = %+v, want one DELETE with the bearer", got)
	}
}

func TestUnpairOfAWorkerTheCloudAlreadyForgotIsDone(t *testing.T) {
	fake, client := newFakeCloud(t)
	fake.on("/api/v1/worker", 401, `{"message":"Unauthenticated."}`)

	if err := client.Unpair(context.Background()); err != nil {
		t.Fatalf("Unpair after the worker was deleted: %v, want nil", err)
	}
}

func TestUnpairFailingOnTheCloudIsAnError(t *testing.T) {
	fake, client := newFakeCloud(t)
	fake.on("/api/v1/worker", 500, `{"message":"Server Error"}`)

	err := client.Unpair(context.Background())
	if err == nil || errors.Is(err, ErrUnpaired) || strings.Contains(err.Error(), workerToken) {
		t.Fatalf("err = %v, want a plain error without the token", err)
	}
}
