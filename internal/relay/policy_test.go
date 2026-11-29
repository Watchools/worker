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
	"testing"
)

// publicIP is what the fake resolver answers for a name the test treats as
// a public host; nothing is ever dialed there.
const publicIP = "93.184.216.34"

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

	resp, err := get(t, fake.policy(true).Client(), "http://panel.example.test:8080/player_api.php")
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

	resp, err := get(t, Policy{AllowLAN: true}.Client(), upstream.URL)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("loopback with relay-allow-lan: %v, %v; want 200", resp, err)
	}

	if err := (Policy{}).control("tcp4", "10.0.0.1:80", nil); !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("control(10.0.0.1) = %v, want ErrBlockedAddress", err)
	}

	if err := (Policy{}).control("tcp4", publicIP+":80", nil); err != nil {
		t.Fatalf("control(public) = %v, want nil", err)
	}
}
