package runner

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/watchools/worker/internal/cloud"
	"github.com/watchools/worker/internal/state"
	"github.com/watchools/worker/internal/version"
)

const (
	testUserCode = "WDXK-4M7P"
	testWorkerID = "9d2f6c1e-4b7a-4c55-9e0d-2a8b3f71c6d4"
)

// statusRunner is a Runner that has not started, waiting for the owner to
// approve testUserCode, with config changed by mutate.
func statusRunner(t *testing.T, mutate func(*Config)) *Runner {
	t.Helper()

	config := Config{
		Name:   "Living room Mac",
		Roots:  []string{"/media/movies", "/media/shows"},
		Listen: ":8737",
		Logger: log.New(io.Discard, "", 0),
	}

	if mutate != nil {
		mutate(&config)
	}

	r := New(config)
	r.status.pairing(testUserCode)

	return r
}

// lanRequest is a GET of path from peer with the Host header host and the
// header pairs given.
func lanRequest(path, peer, host string, headers ...string) *http.Request {
	request := httptest.NewRequest(http.MethodGet, path, nil)
	request.RemoteAddr = peer
	request.Host = host

	for i := 0; i+1 < len(headers); i += 2 {
		request.Header.Set(headers[i], headers[i+1])
	}

	return request
}

func serveLan(r *Runner, request *http.Request) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	r.lan.ServeHTTP(recorder, request)

	return recorder
}

// assertNoCORS fails when any Access-Control-* header went out.
func assertNoCORS(t *testing.T, recorder *httptest.ResponseRecorder) {
	t.Helper()

	for name := range recorder.Header() {
		if strings.HasPrefix(strings.ToLower(name), "access-control-") {
			t.Fatalf("response carries %s: %v", name, recorder.Header())
		}
	}
}

func TestLanPairingAnswersOnlyALocalRequestWhilePairing(t *testing.T) {
	const lanPeer = "192.168.1.5:51000"

	cases := []struct {
		name    string
		mutate  func(*Config)
		peer    string
		host    string
		headers []string
		local   bool
	}{
		{name: "lan ip host", peer: lanPeer, host: "192.168.1.10:8737", local: true},
		{name: "mdns name", peer: lanPeer, host: "nas.local:8737", local: true},
		{name: "mdns name in upper case", peer: lanPeer, host: "NAS.LOCAL:8737", local: true},
		{name: "localhost", peer: "127.0.0.1:51000", host: "localhost:8737", local: true},
		{name: "host without port", peer: lanPeer, host: "192.168.1.10", local: true},
		{name: "ipv6 link local", peer: "[fe80::1%en0]:51000", host: "[fe80::2]:8737", local: true},
		{name: "ipv6 unique local", peer: "[fd12::5]:51000", host: "[fd12::10]:8737", local: true},
		{name: "ipv4 mapped peer", peer: "[::ffff:10.0.0.5]:51000", host: "10.0.0.2:8737", local: true},
		{
			name:   "advertised host",
			mutate: func(c *Config) { c.Advertise = "media-box:9000" },
			peer:   lanPeer,
			host:   "Media-Box:9000",
			local:  true,
		},
		{name: "dns rebinding host", peer: lanPeer, host: "rebind.attacker.example:8737"},
		{name: "bare name", peer: lanPeer, host: "media-box:8737"},
		{name: "empty host", peer: lanPeer, host: ""},
		{name: "public peer", peer: "203.0.113.7:51000", host: "192.168.1.10:8737"},
		{name: "public host behind snat", peer: lanPeer, host: "203.0.113.7:8737"},
		{name: "unparsable peer", peer: "pipe", host: "192.168.1.10:8737"},
		{name: "x-forwarded-for", peer: lanPeer, host: "192.168.1.10:8737", headers: []string{"X-Forwarded-For", "1.2.3.4"}},
		{name: "x-forwarded-host", peer: lanPeer, host: "192.168.1.10:8737", headers: []string{"X-Forwarded-Host", "a.b"}},
		{name: "forwarded", peer: lanPeer, host: "192.168.1.10:8737", headers: []string{"Forwarded", "for=1.2.3.4"}},
		{name: "x-real-ip", peer: lanPeer, host: "192.168.1.10:8737", headers: []string{"X-Real-Ip", "1.2.3.4"}},
		{name: "cf-connecting-ip", peer: lanPeer, host: "192.168.1.10:8737", headers: []string{"Cf-Connecting-Ip", "1.2.3.4"}},
		{name: "cf-ray", peer: "127.0.0.1:51000", host: "localhost:8737", headers: []string{"Cf-Ray", "8f00-AMS"}},
		{
			name:   "published by remote url",
			mutate: func(c *Config) { c.RemoteHost = "media.example.com" },
			peer:   lanPeer,
			host:   "192.168.1.10:8737",
		},
		{
			name:   "published by tunnel token",
			mutate: func(c *Config) { c.TunnelToken = "owner-tunnel-token-secret" },
			peer:   lanPeer,
			host:   "192.168.1.10:8737",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := statusRunner(t, tc.mutate)
			headers := append([]string{"Origin", "http://evil.example"}, tc.headers...)
			recorder := serveLan(r, lanRequest("/v1/pairing", tc.peer, tc.host, headers...))

			assertNoCORS(t, recorder)

			if recorder.Header().Get("Cache-Control") != "no-store" ||
				recorder.Header().Get("Content-Type") != "application/json" {
				t.Fatalf("headers = %v, want no-store JSON", recorder.Header())
			}

			if !tc.local {
				if recorder.Code != http.StatusNotFound || recorder.Body.String() != `{"error":"not_pairing"}`+"\n" {
					t.Fatalf("answer = %d %q, want 404 not_pairing", recorder.Code, recorder.Body.String())
				}

				return
			}

			want := `{"user_code":"WDXK-4M7P","name":"Living room Mac"}` + "\n"
			if recorder.Code != http.StatusOK || recorder.Body.String() != want {
				t.Fatalf("answer = %d %q, want 200 %q", recorder.Code, recorder.Body.String(), want)
			}
		})
	}
}

func TestLanPairingIsNotPairingOutsideTheApprovalWait(t *testing.T) {
	cases := map[string]func(*pairingStatus){
		"connecting": func(s *pairingStatus) { s.connecting() },
		"paired":     func(s *pairingStatus) { s.paired() },
	}

	for name, move := range cases {
		t.Run(name, func(t *testing.T) {
			r := statusRunner(t, nil)
			move(r.status)

			recorder := serveLan(r, lanRequest("/v1/pairing", "192.168.1.5:51000", "192.168.1.10:8737"))

			assertNoCORS(t, recorder)

			if recorder.Code != http.StatusNotFound || recorder.Body.String() != `{"error":"not_pairing"}`+"\n" ||
				recorder.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("answer = %d %q %v, want 404 not_pairing", recorder.Code, recorder.Body.String(), recorder.Header())
			}
		})
	}
}

func TestLanPairingOfAPairedWorkerStaysWithTheRunnerAndOtherRoutesReachTheServer(t *testing.T) {
	r := statusRunner(t, nil)
	r.state = &state.State{
		WorkerID: testWorkerID,
		Token:    "worker-token-secret",
	}
	r.activate()

	pairing := serveLan(r, lanRequest("/v1/pairing", "192.168.1.5:51000", "192.168.1.10:8737"))
	if pairing.Code != http.StatusNotFound || pairing.Body.String() != `{"error":"not_pairing"}`+"\n" {
		t.Fatalf("pairing = %d %q, want 404 not_pairing", pairing.Code, pairing.Body.String())
	}

	ping := serveLan(r, lanRequest("/v1/ping", "192.168.1.5:51000", "192.168.1.10:8737"))

	var body map[string]any
	if err := json.Unmarshal(ping.Body.Bytes(), &body); err != nil || body["worker_id"] != testWorkerID {
		t.Fatalf("ping = %d %q, want the serve package's answer", ping.Code, ping.Body.String())
	}
}

func TestLanPairingURLsKeepOnlyTheLANURLRule(t *testing.T) {
	endpoints := []cloud.Endpoint{}
	for _, url := range []string{
		"http://192.168.1.20:8737",
		"http://nas.local:9000",
		"http://8.8.8.8:8737",
		"http://10.0.0.7",
		"https://172.16.0.4:8737",
		"http://[fe80::1]:8737",
		"http://[fe80::1%25en0]:8737",
		"http://[::1]:8737",
		"http://169.254.10.1:80",
		"http://127.0.0.1:8737/path",
		"http://user@10.0.0.9:8737",
		"http://172.32.0.1:8737",
		"http://[fd00::4]:8737",
	} {
		endpoints = append(endpoints, cloud.Endpoint{Transport: cloud.TransportLAN, URL: url})
	}

	got := lanPairingURLs(endpoints)
	want := []string{
		"http://192.168.1.20:8737",
		"http://[fe80::1]:8737",
		"http://[::1]:8737",
		"http://169.254.10.1:80",
		"http://[fd00::4]:8737",
	}

	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("lanPairingURLs = %v, want %v", got, want)
	}
}

func TestLanPairingURLsSendAtMostEight(t *testing.T) {
	endpoints := []cloud.Endpoint{}
	for i := range 12 {
		endpoints = append(endpoints, cloud.Endpoint{
			Transport: cloud.TransportLAN,
			URL:       fmt.Sprintf("http://10.0.0.%d:8737", i+1),
		})
	}

	if got := lanPairingURLs(endpoints); len(got) != 8 || got[7] != "http://10.0.0.8:8737" {
		t.Fatalf("lanPairingURLs = %v, want the first 8", got)
	}
}

func TestLanPairingFollowsTheRunnerFromPairStartToPaired(t *testing.T) {
	h := newHarness(t, t.TempDir())

	pending := make([]string, 100000)
	for i := range pending {
		pending[i] = `{"error":"authorization_pending","interval":5}`
	}

	h.cloud.tokenReplay = pending
	pairingURL := fmt.Sprintf("http://127.0.0.1:%d/v1/pairing", h.port)

	stop := h.start()
	stopped := false
	t.Cleanup(func() {
		if !stopped {
			_ = stop()
		}
	})

	// 1. While the owner has not approved, the LAN shows the code and the
	// pair/start carried the LAN URL.
	status, body := getUntil(t, pairingURL, http.StatusOK)
	if body != `{"user_code":"ABCD-EFGH","name":"Test Mac"}`+"\n" {
		t.Fatalf("pairing = %d %q", status, body)
	}

	h.cloud.mu.Lock()
	lans := h.cloud.startLANs[0]
	h.cloud.tokenReplay = nil
	h.cloud.mu.Unlock()

	if fmt.Sprint(lans) != fmt.Sprintf("[http://127.0.0.1:%d]", h.port) {
		t.Fatalf("pair/start lan = %v, want the advertised LAN URL", lans)
	}

	// 2. Approved, the worker polls and the code is gone.
	h.cloud.waitFor(func(f *fakeCloud) bool {
		return len(f.polls) >= 1
	})

	if status, body := getUntil(t, pairingURL, http.StatusNotFound); body != `{"error":"not_pairing"}`+"\n" {
		t.Fatalf("pairing after approval = %d %q", status, body)
	}

	stopped = true
	if err := stop(); err != nil {
		t.Fatalf("Run: %v", err)
	}
}

// getUntil GETs url until it answers want, or fails the test.
func getUntil(t *testing.T, url string, want int) (int, string) {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)

	for {
		response, err := http.Get(url)
		if err == nil {
			raw, _ := io.ReadAll(response.Body)
			_ = response.Body.Close()

			if response.StatusCode == want {
				return response.StatusCode, string(raw)
			}
		}

		if time.Now().After(deadline) {
			t.Fatalf("GET %s never answered %d", url, want)
		}

		time.Sleep(5 * time.Millisecond)
	}
}

func TestStatusPageShowsTheCodeAndRootsToALocalRequest(t *testing.T) {
	r := statusRunner(t, nil)
	recorder := serveLan(r, lanRequest("/", "192.168.1.5:51000", "192.168.1.10:8737"))
	page := recorder.Body.String()

	assertNoCORS(t, recorder)

	if recorder.Code != http.StatusOK ||
		recorder.Header().Get("Content-Type") != "text/html; charset=utf-8" ||
		recorder.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("answer = %d %v", recorder.Code, recorder.Header())
	}

	for _, want := range []string{
		"Living room Mac",
		version.Version,
		"pairing",
		testUserCode,
		"/media/movies",
		"/media/shows",
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("page lacks %q:\n%s", want, page)
		}
	}
}

func TestStatusPageHidesTheCodeAndRootsFromANonLocalRequest(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Config)
		peer   string
		host   string
		header []string
	}{
		{name: "rebinding host", peer: "192.168.1.5:51000", host: "rebind.attacker.example:8737"},
		{name: "public peer", peer: "203.0.113.7:51000", host: "192.168.1.10:8737"},
		{name: "proxied", peer: "127.0.0.1:51000", host: "localhost:8737", header: []string{"Cf-Ray", "8f00-AMS"}},
		{
			name:   "published",
			mutate: func(c *Config) { c.RemoteHost = "media.example.com" },
			peer:   "192.168.1.5:51000",
			host:   "192.168.1.10:8737",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := statusRunner(t, tc.mutate)
			recorder := serveLan(r, lanRequest("/", tc.peer, tc.host, tc.header...))
			page := recorder.Body.String()

			assertNoCORS(t, recorder)

			if recorder.Code != http.StatusOK || !strings.Contains(page, "own network") ||
				!strings.Contains(page, "pairing") {
				t.Fatalf("answer = %d:\n%s", recorder.Code, page)
			}

			if strings.Contains(page, testUserCode) || strings.Contains(page, "/media/movies") {
				t.Fatalf("a non-local page shows the code or a root:\n%s", page)
			}
		})
	}
}

func TestStatusPageEscapesTheWorkerName(t *testing.T) {
	r := statusRunner(t, func(c *Config) {
		c.Name = `<script>alert(1)</script>`
		c.Roots = []string{`/media/<img src=x onerror=alert(1)>`}
	})

	page := serveLan(r, lanRequest("/", "192.168.1.5:51000", "192.168.1.10:8737")).Body.String()

	if strings.Contains(page, "<script>") || strings.Contains(page, "<img") ||
		!strings.Contains(page, "&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Fatalf("page does not escape the name and roots:\n%s", page)
	}
}

func TestStatusPageOfAPairedWorkerShowsNoSecret(t *testing.T) {
	r := statusRunner(t, nil)
	r.state = &state.State{
		WorkerID: testWorkerID,
		Token:    "worker-token-secret",
	}
	r.activate()

	recorder := serveLan(r, lanRequest("/", "192.168.1.5:51000", "192.168.1.10:8737"))
	page := recorder.Body.String()

	if recorder.Code != http.StatusOK || !strings.Contains(page, "paired") || !strings.Contains(page, "/media/movies") {
		t.Fatalf("answer = %d:\n%s", recorder.Code, page)
	}

	for _, secret := range []string{testWorkerID, "worker-token-secret", testUserCode} {
		if strings.Contains(page, secret) {
			t.Fatalf("page shows %q:\n%s", secret, page)
		}
	}
}

func TestStatusPageOfADormantWorkerNamesThePairCommand(t *testing.T) {
	r := statusRunner(t, nil)
	r.status.dormant()

	page := serveLan(r, lanRequest("/", "203.0.113.7:51000", "192.168.1.10:8737")).Body.String()

	if !strings.Contains(page, "dormant") || !strings.Contains(page, "watchools-worker pair") {
		t.Fatalf("page:\n%s", page)
	}
}

func TestStatusPageSaysConnectingBeforeACode(t *testing.T) {
	r := statusRunner(t, nil)
	r.status.connecting()

	page := serveLan(r, lanRequest("/", "192.168.1.5:51000", "192.168.1.10:8737")).Body.String()

	if !strings.Contains(page, "connecting") || strings.Contains(page, testUserCode) {
		t.Fatalf("page:\n%s", page)
	}
}
