package relay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// publicIP is what the fake resolver answers for a name the test treats as
// a public host; nothing is ever dialed there.
const publicIP = "93.184.216.34"

// otherPublicIP is a second public host, told apart from publicIP in the
// dial record.
const otherPublicIP = "93.184.216.35"

// fakeNet resolves names from a table and dials every allowed address to
// one httptest listener, recording what the policy asked for.
type fakeNet struct {
	t      *testing.T
	target string
	hosts  map[string]string

	mu     sync.Mutex
	dialed []string
}

func newFakeNet(t *testing.T, upstream *httptest.Server, hosts map[string]string) *fakeNet {
	t.Helper()

	return &fakeNet{
		t:      t,
		target: upstream.Listener.Addr().String(),
		hosts:  hosts,
	}
}

func (f *fakeNet) resolve(_ context.Context, host string) ([]netip.Addr, error) {
	ip, ok := f.hosts[host]
	if !ok {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}

	return []netip.Addr{
		netip.MustParseAddr(ip),
	}, nil
}

func (f *fakeNet) dial(ctx context.Context, network, address string) (net.Conn, error) {
	f.mu.Lock()
	f.dialed = append(f.dialed, address)
	f.mu.Unlock()

	var dialer net.Dialer

	return dialer.DialContext(ctx, network, f.target)
}

func (f *fakeNet) dials() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]string{}, f.dialed...)
}

func (f *fakeNet) policy(allowLAN bool) Policy {
	return Policy{
		AllowLAN: allowLAN,
		Resolve:  f.resolve,
		Dial:     f.dial,
	}
}

func okUpstream(t *testing.T) *httptest.Server {
	t.Helper()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(upstream.Close)

	return upstream
}

func get(t *testing.T, client *http.Client, url string) (*http.Response, error) {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}

	resp, err := client.Do(req)
	if err == nil {
		t.Cleanup(func() { _ = resp.Body.Close() })
	}

	return resp, err
}

func TestPolicyRefusesPrivateAndSpecialAddresses(t *testing.T) {
	for _, raw := range []string{
		"127.0.0.1",
		"127.8.8.8",
		"::1",
		"10.0.0.1",
		"172.16.0.1",
		"172.31.255.255",
		"192.168.1.1",
		"169.254.169.254",
		"fe80::1",
		"100.64.0.1",
		"100.127.255.255",
		"fc00::1",
		"fd12:3456::1",
		"fec0::1",
		"feff:ffff::1",
		"0.0.0.0",
		"0.1.2.3",
		"::",
		"224.0.0.1",
		"239.255.255.250",
		"ff02::1",
		"255.255.255.255",
		"::ffff:10.0.0.1",
		"::ffff:127.0.0.1",
		"::ffff:169.254.169.254",
	} {
		if (Policy{}).Allows(netip.MustParseAddr(raw)) {
			t.Errorf("Allows(%s) = true, want false", raw)
		}
	}
}

func TestPolicyAllowsPublicAddresses(t *testing.T) {
	for _, raw := range []string{
		publicIP,
		"100.63.255.255",
		"100.128.0.1",
		"172.32.0.1",
		"2606:4700:4700::1111",
		"::ffff:" + publicIP,
	} {
		if !(Policy{}).Allows(netip.MustParseAddr(raw)) {
			t.Errorf("Allows(%s) = false, want true", raw)
		}
	}
}

func TestRelayAllowLANOpensTheHomeNetworkButNotBroadcastOrMulticast(t *testing.T) {
	lan := Policy{AllowLAN: true}

	for _, raw := range []string{
		"192.168.1.1",
		"10.0.0.1",
		"172.16.0.1",
		"100.64.0.1",
		"127.0.0.1",
		"169.254.1.1",
		"fd12:3456::1",
		"fec0::1",
		"::ffff:10.0.0.1",
	} {
		if !lan.Allows(netip.MustParseAddr(raw)) {
			t.Errorf("relay-allow-lan Allows(%s) = false, want true", raw)
		}
	}

	for _, raw := range []string{
		"0.0.0.0",
		"::",
		"224.0.0.1",
		"ff02::1",
		"255.255.255.255",
	} {
		if lan.Allows(netip.MustParseAddr(raw)) {
			t.Errorf("relay-allow-lan Allows(%s) = true, want false", raw)
		}
	}
}

func TestTheClientRefusesAHostThatResolvesToABlockedAddress(t *testing.T) {
	upstream := okUpstream(t)

	for _, ip := range []string{
		"192.168.1.1",
		"127.0.0.1",
		"169.254.169.254",
		"100.64.0.1",
		"::ffff:10.0.0.1",
	} {
		t.Run(ip, func(t *testing.T) {
			fake := newFakeNet(t, upstream, map[string]string{
				"panel.example.test": ip,
			})

			_, err := get(t, fake.policy(false).Client(), "http://panel.example.test:8080/player_api.php")
			if !errors.Is(err, ErrBlockedAddress) {
				t.Fatalf("err = %v, want ErrBlockedAddress", err)
			}

			if dials := fake.dials(); len(dials) != 0 {
				t.Fatalf("dialed %v for a blocked address", dials)
			}
		})
	}
}

func TestRelayAllowLANLetsAHomeNetworkProviderThrough(t *testing.T) {
	fake := newFakeNet(t, okUpstream(t), map[string]string{
		"panel.example.test": "192.168.1.1",
	})

	resp, err := getAsLANHost(t, fake.policy(true).Client(), "http://panel.example.test:8080/player_api.php")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	if dials := fake.dials(); len(dials) != 1 || dials[0] != "192.168.1.1:8080" {
		t.Fatalf("dialed %v, want the resolved address the policy checked", dials)
	}
}

func TestARedirectToAPrivateHostIsRefusedAtItsHop(t *testing.T) {
	var upstream *httptest.Server

	upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/to-name":
			http.Redirect(w, r, "http://private.example.test/secret", http.StatusFound)
		case "/to-literal":
			http.Redirect(w, r, upstream.URL+"/secret", http.StatusFound)
		default:
			_, _ = io.WriteString(w, "secret")
		}
	}))
	t.Cleanup(upstream.Close)

	fake := newFakeNet(t, upstream, map[string]string{
		"public.example.test":  publicIP,
		"private.example.test": "10.0.0.5",
	})

	for _, path := range []string{
		"/to-name",
		"/to-literal",
	} {
		_, err := get(t, fake.policy(false).Client(), "http://public.example.test"+path)
		if !errors.Is(err, ErrBlockedAddress) {
			t.Fatalf("%s: err = %v, want ErrBlockedAddress", path, err)
		}
	}
}

func TestTheClientFollowsAtMostThreeRedirects(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var hop int
		if _, err := fmt.Sscanf(r.URL.Path, "/hop/%d", &hop); err != nil || hop == 0 {
			_, _ = io.WriteString(w, "end")

			return
		}

		http.Redirect(w, r, fmt.Sprintf("/hop/%d", hop-1), http.StatusFound)
	}))
	t.Cleanup(upstream.Close)

	fake := newFakeNet(t, upstream, map[string]string{
		"public.example.test": publicIP,
	})
	client := fake.policy(false).Client()

	resp, err := get(t, client, "http://public.example.test/hop/3")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("three redirects: %v, %v; want 200", resp, err)
	}

	if _, err := get(t, client, "http://public.example.test/hop/4"); !errors.Is(err, ErrTooManyRedirects) {
		t.Fatalf("four redirects: err = %v, want ErrTooManyRedirects", err)
	}
}

func TestPolicyJudgesAnEmbeddedIPv4AsTheIPv4ItCarries(t *testing.T) {
	cases := []struct {
		addr     string
		allowed  bool
		allowLAN bool
	}{
		// NAT64 well-known prefix, the IPv4 in the last 32 bits.
		{addr: "64:ff9b::c0a8:101", allowed: false, allowLAN: true},
		{addr: "64:ff9b::7f00:1", allowed: false, allowLAN: true},
		{addr: "64:ff9b::a9fe:a9fe", allowed: false, allowLAN: true},
		{addr: "64:ff9b::e000:1", allowed: false, allowLAN: false},
		{addr: "64:ff9b::c0a8:101%en0", allowed: false, allowLAN: true},
		{addr: "64:ff9b::5db8:d822", allowed: true, allowLAN: true},
		// NAT64 local-use prefix: a translator on the operator's own network,
		// whatever IPv4 it carries.
		{addr: "64:ff9b:1::c0a8:101", allowed: false, allowLAN: true},
		{addr: "64:ff9b:1:c0a8:1:100::", allowed: false, allowLAN: true},
		{addr: "64:ff9b:1::5db8:d822", allowed: false, allowLAN: true},
		// 6to4, the IPv4 in bits 16 to 48.
		{addr: "2002:c0a8:101::1", allowed: false, allowLAN: true},
		{addr: "2002:a00:1::", allowed: false, allowLAN: true},
		{addr: "2002:ffff:ffff::1", allowed: false, allowLAN: false},
		{addr: "2002:5db8:d822::1", allowed: true, allowLAN: true},
		// IPv4-compatible, ::a.b.c.d.
		{addr: "::192.168.1.1", allowed: false, allowLAN: true},
		{addr: "::10.0.0.1", allowed: false, allowLAN: true},
		{addr: "::" + publicIP, allowed: true, allowLAN: true},
	}

	for _, c := range cases {
		addr := netip.MustParseAddr(c.addr)

		if got := (Policy{}).Allows(addr); got != c.allowed {
			t.Errorf("Allows(%s) = %t, want %t", c.addr, got, c.allowed)
		}

		if got := (Policy{AllowLAN: true}).Allows(addr); got != c.allowLAN {
			t.Errorf("relay-allow-lan Allows(%s) = %t, want %t", c.addr, got, c.allowLAN)
		}
	}

	// :: and ::1 keep their own verdicts rather than reading as 0.0.0.0/8.
	if (Policy{}).Allows(netip.MustParseAddr("::1")) || !(Policy{AllowLAN: true}).Allows(netip.MustParseAddr("::1")) {
		t.Error("::1 lost its loopback verdict")
	}
}

// redirectingUpstream redirects /to-other to another public host and
// /to-same to a path on the host it was asked on.
func redirectingUpstream(t *testing.T) *httptest.Server {
	t.Helper()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/to-other":
			http.Redirect(w, r, "http://other.example.test/end", http.StatusFound)
		case "/to-same":
			http.Redirect(w, r, "/end", http.StatusFound)
		case "/to-https":
			http.Redirect(w, r, "https://public.example.test/end", http.StatusFound)
		default:
			_, _ = io.WriteString(w, "end")
		}
	}))
	t.Cleanup(upstream.Close)

	return upstream
}

func TestTheBoundClientRefusesARedirectToAnotherHost(t *testing.T) {
	fake := newFakeNet(t, redirectingUpstream(t), map[string]string{
		"public.example.test": publicIP,
		"other.example.test":  otherPublicIP,
	})
	bound := fake.policy(false).BoundClient()

	for _, path := range []string{
		"/to-other",
		"/to-https",
	} {
		if _, err := get(t, bound, "http://public.example.test"+path); !errors.Is(err, ErrBlockedRedirect) {
			t.Fatalf("%s: err = %v, want ErrBlockedRedirect", path, err)
		}
	}

	for _, dial := range fake.dials() {
		if strings.HasPrefix(dial, otherPublicIP+":") {
			t.Fatalf("dialed %v, want the bound host alone", fake.dials())
		}
	}

	resp, err := get(t, bound, "http://public.example.test/to-same")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("same-host redirect: %v, %v; want 200", resp, err)
	}

	resp, err = get(t, fake.policy(false).Client(), "http://public.example.test/to-other")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("free client, cross-host redirect: %v, %v; want 200", resp, err)
	}
}

func TestTheClientRefusesWhatTheRelayNeverSends(t *testing.T) {
	upstream := okUpstream(t)
	fake := newFakeNet(t, upstream, map[string]string{
		"public.example.test": publicIP,
	})
	client := fake.policy(false).Client()

	cases := map[string]func() *http.Request{
		"POST": func() *http.Request {
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://public.example.test/",
				strings.NewReader("x"))

			return req
		},
		"userinfo": func() *http.Request {
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://u:p@public.example.test/", nil)

			return req
		},
		"cookie": func() *http.Request {
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://public.example.test/", nil)
			req.Header.Set("Cookie", "a=b")

			return req
		},
		"authorization": func() *http.Request {
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://public.example.test/", nil)
			req.Header.Set("Authorization", "Bearer x")

			return req
		},
		"ftp": func() *http.Request {
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "ftp://public.example.test/", nil)

			return req
		},
	}

	for name, build := range cases {
		resp, err := client.Do(build())
		if err == nil {
			_ = resp.Body.Close()
		}

		if !errors.Is(err, ErrRefusedRequest) {
			t.Errorf("%s: err = %v, want ErrRefusedRequest", name, err)
		}
	}

	if dials := fake.dials(); len(dials) != 0 {
		t.Fatalf("dialed %v for refused requests", dials)
	}
}

func TestTheRealDialerChecksTheAddressItConnectsTo(t *testing.T) {
	upstream := okUpstream(t)

	if _, err := get(t, Policy{}.Client(), upstream.URL); !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("loopback literal: err = %v, want ErrBlockedAddress", err)
	}

	resp, err := getAsLANHost(t, Policy{AllowLAN: true}.Client(), upstream.URL)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("loopback with relay-allow-lan: %v, %v; want 200", resp, err)
	}

	publicOnly := context.WithValue(t.Context(), lanVerdictKey, false)

	if err := controlContext(publicOnly, "tcp4", "10.0.0.1:80", nil); !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("controlContext(10.0.0.1) = %v, want ErrBlockedAddress", err)
	}

	if err := controlContext(publicOnly, "tcp4", publicIP+":80", nil); err != nil {
		t.Fatalf("controlContext(public) = %v, want nil", err)
	}
}

func TestARedirectHopCarriesNoReferer(t *testing.T) {
	var (
		mu       sync.Mutex
		referers = map[string]string{}
	)

	var upstream *httptest.Server

	upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		referers[r.URL.Path] = r.Header.Get("Referer")
		mu.Unlock()

		if r.URL.Path == "/live/user/secret/1.ts" {
			http.Redirect(w, r, upstream.URL+"/end", http.StatusFound)

			return
		}

		_, _ = io.WriteString(w, "end")
	}))
	t.Cleanup(upstream.Close)

	policy := Policy{AllowLAN: true}

	for name, client := range map[string]*http.Client{
		"free":  policy.Client(),
		"bound": policy.BoundClient(),
	} {
		resp, err := getAsLANHost(t, client, upstream.URL+"/live/user/secret/1.ts")
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: %v, %v; want 200", name, resp, err)
		}

		mu.Lock()
		got := referers["/end"]
		mu.Unlock()

		if got != "" {
			t.Errorf("%s: the redirect hop sent Referer %q, want none", name, got)
		}
	}
}

// getAsLANHost is get with the request's own host named as the LAN host, the
// way a relay session names its provider.
func getAsLANHost(t *testing.T, client *http.Client, rawURL string) (*http.Response, error) {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, rawURL, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}

	req = req.WithContext(WithLANHost(req.Context(), req.URL.Hostname()))

	resp, err := client.Do(req)
	if err == nil {
		t.Cleanup(func() { _ = resp.Body.Close() })
	}

	return resp, err
}

func TestRelayAllowLANWithoutALANHostRefusesAPrivateAddress(t *testing.T) {
	fake := newFakeNet(t, okUpstream(t), map[string]string{
		"panel.example.test": "192.168.1.1",
	})

	_, err := get(t, fake.policy(true).Client(), "http://panel.example.test:8080/player_api.php")
	if !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("err = %v, want ErrBlockedAddress", err)
	}

	if dials := fake.dials(); len(dials) != 0 {
		t.Fatalf("dialed %v for a private address with no LAN host", dials)
	}
}

func TestRelayAllowLANWithTheLANHostLetsThatHostThrough(t *testing.T) {
	for name, c := range map[string]struct {
		host    string
		ip      string
		url     string
		lanHost string
		dialed  string
	}{
		"name":            {host: "panel.example.test", ip: "192.168.1.1", url: "http://panel.example.test:8080/x", lanHost: "panel.example.test", dialed: "192.168.1.1:8080"},
		"name any case":   {host: "panel.example.test", ip: "192.168.1.1", url: "http://panel.example.test:8080/x", lanHost: "PANEL.Example.Test", dialed: "192.168.1.1:8080"},
		"fec0 site-local": {host: "panel.example.test", ip: "fec0::1", url: "http://panel.example.test:8080/x", lanHost: "panel.example.test", dialed: "[fec0::1]:8080"},
		"ipv4 literal":    {url: "http://192.168.1.1:8080/x", lanHost: "192.168.1.1", dialed: "192.168.1.1:8080"},
		"ipv6 literal":    {url: "http://[fd12::1]:8080/x", lanHost: "fd12::1", dialed: "[fd12::1]:8080"},
	} {
		t.Run(name, func(t *testing.T) {
			fake := newFakeNet(t, okUpstream(t), map[string]string{
				c.host: c.ip,
			})

			req, err := http.NewRequestWithContext(WithLANHost(t.Context(), c.lanHost), http.MethodGet, c.url, nil)
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}

			resp, err := fake.policy(true).Client().Do(req)
			if err != nil {
				t.Fatalf("GET: %v", err)
			}

			_ = resp.Body.Close()

			if dials := fake.dials(); len(dials) != 1 || dials[0] != c.dialed {
				t.Fatalf("dialed %v, want [%s]", dials, c.dialed)
			}
		})
	}
}

func TestRelayAllowLANDoesNotOpenAnotherHostThatResolvesPrivate(t *testing.T) {
	var upstream *httptest.Server

	upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/to-other" {
			http.Redirect(w, r, "http://other.example.test/secret", http.StatusFound)

			return
		}

		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(upstream.Close)

	fake := newFakeNet(t, upstream, map[string]string{
		"panel.example.test": "192.168.1.1",
		"other.example.test": "10.0.0.5",
	})

	for name, url := range map[string]string{
		"direct":   "http://other.example.test/secret",
		"redirect": "http://panel.example.test/to-other",
	} {
		req, err := http.NewRequestWithContext(WithLANHost(t.Context(), "panel.example.test"), http.MethodGet, url, nil)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}

		resp, err := fake.policy(true).Client().Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}

		if !errors.Is(err, ErrBlockedAddress) {
			t.Fatalf("%s: err = %v, want ErrBlockedAddress", name, err)
		}
	}

	for _, dial := range fake.dials() {
		if strings.HasPrefix(dial, "10.0.0.5:") {
			t.Fatalf("dialed %v, want the LAN host alone", fake.dials())
		}
	}
}

func TestTheSharedClientDialsForEveryFetch(t *testing.T) {
	var opened atomic.Int32

	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	upstream.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			opened.Add(1)
		}
	}
	upstream.Start()
	t.Cleanup(upstream.Close)

	for _, tc := range []struct {
		name   string
		client *http.Client
		want   int32
	}{
		{"Client", Policy{AllowLAN: true}.Client(), 1},
		{"SharedClient", Policy{AllowLAN: true}.SharedClient(), 2},
	} {
		opened.Store(0)

		for range 2 {
			resp, err := getAsLANHost(t, tc.client, upstream.URL)
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}

			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}

		if got := opened.Load(); got != tc.want {
			t.Fatalf("%s opened %d connections for two fetches, want %d", tc.name, got, tc.want)
		}
	}
}

func TestTheRealDialerAppliesTheLANVerdictAtConnectTime(t *testing.T) {
	upstream := okUpstream(t)

	if _, err := get(t, Policy{AllowLAN: true}.Client(), upstream.URL); !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("loopback literal, no LAN host: err = %v, want ErrBlockedAddress", err)
	}

	resp, err := getAsLANHost(t, Policy{AllowLAN: true}.Client(), upstream.URL)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("loopback literal as the LAN host: %v, %v; want 200", resp, err)
	}

	if _, err := getAsLANHost(t, Policy{}.Client(), upstream.URL); !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("loopback literal as the LAN host, no relay-allow-lan: err = %v, want ErrBlockedAddress", err)
	}
}
