// Package relay fetches an IPTV provider's lists and guide for a browser that
// cannot reach the provider itself: the app opens a relay session with a
// cloud-signed grant and the provider credential, and the worker fetches only
// from the provider host the grant names and from public hosts, never from
// the worker's own network unless the owner opted in.
package relay

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"
)

// Typed fetch refusals. A client error wraps one of them when the policy, not
// the network, stopped the request.
var (
	// ErrBlockedAddress is a resolved or dialed address the policy denies.
	ErrBlockedAddress = errors.New("relay: blocked address")
	// ErrTooManyRedirects is a fourth redirect.
	ErrTooManyRedirects = errors.New("relay: too many redirects")
	// ErrRefusedRequest is a request the relay never sends: a method other
	// than GET or HEAD, a scheme other than http or https, userinfo, or a
	// Cookie or Authorization header.
	ErrRefusedRequest = errors.New("relay: refused request")
	// ErrBlockedRedirect is a redirect of a host-bound fetch to another
	// scheme, host or port than the one it started on.
	ErrBlockedRedirect = errors.New("relay: redirect off the bound host")
)

// MaxRedirects is how many redirects one fetch follows.
const MaxRedirects = 3

const (
	dialTimeout      = 10 * time.Second
	handshakeTimeout = 10 * time.Second
)

// cgnat is the shared address space of RFC 6598, which netip has no
// predicate for; a carrier's or a VPN's hosts live there.
var cgnat = netip.MustParsePrefix("100.64.0.0/10")

// thisNetwork is 0.0.0.0/8: an address in it reaches the local host on some
// systems.
var thisNetwork = netip.MustParsePrefix("0.0.0.0/8")

var broadcast = netip.MustParseAddr("255.255.255.255")

// The IPv6 forms that carry an IPv4 address a translator or a tunnel
// reaches: NAT64's well-known (RFC 6052) and local-use (RFC 8215) prefixes,
// 6to4 (RFC 3056) and the deprecated IPv4-compatible form.
var (
	nat64WellKnown = netip.MustParsePrefix("64:ff9b::/96")
	nat64LocalUse  = netip.MustParsePrefix("64:ff9b:1::/48")
	sixToFour      = netip.MustParsePrefix("2002::/16")
	ipv4Compatible = netip.MustParsePrefix("::/96")
)

// Resolver returns the addresses of host.
type Resolver func(ctx context.Context, host string) ([]netip.Addr, error)

// DialFunc connects to address, always an IP literal and a port.
type DialFunc func(ctx context.Context, network, address string) (net.Conn, error)

// Policy decides which addresses a relay fetch may connect to. The check
// runs at connect time on every address a host resolves to and on every
// redirect hop, so a DNS answer or a Location header cannot steer a fetch
// into the worker's network.
type Policy struct {
	// AllowLAN is the owner's relay-allow-lan: it opens loopback, RFC 1918,
	// link-local, CGNAT, ULA and NAT64 local-use addresses for a provider on
	// the home network.
	// Unspecified, multicast and broadcast addresses stay denied.
	AllowLAN bool
	// Resolve looks a host name up; nil is the system resolver.
	Resolve Resolver
	// Dial connects to a checked address; nil is a net.Dialer whose Control
	// checks the address again as the socket connects.
	Dial DialFunc
}

// Allows reports whether a fetch may connect to addr. An IPv4-mapped IPv6
// address is judged as the IPv4 address it carries, and a NAT64 well-known,
// 6to4 or IPv4-compatible one as itself and as the IPv4 address it carries.
// The NAT64 local-use prefix is a local network, like ULA: where its
// operator put the IPv4 is not knowable from the address.
func (p Policy) Allows(addr netip.Addr) bool {
	// A zone would keep the address out of every prefix check below.
	addr = addr.Unmap().WithZone("")

	if embedded, ok := embeddedIPv4(addr); ok && !p.allows(embedded) {
		return false
	}

	return p.allows(addr)
}

func (p Policy) allows(addr netip.Addr) bool {
	switch {
	case !addr.IsValid(), addr.IsUnspecified(), thisNetwork.Contains(addr), addr == broadcast,
		addr.IsMulticast(), addr.IsInterfaceLocalMulticast(), addr.IsLinkLocalMulticast():
		return false
	case p.AllowLAN:
		return true
	}

	return !addr.IsLoopback() && !addr.IsPrivate() && !addr.IsLinkLocalUnicast() && !cgnat.Contains(addr) &&
		!nat64LocalUse.Contains(addr)
}

// embeddedIPv4 is the IPv4 address a NAT64 well-known, 6to4 or
// IPv4-compatible address carries; ok is false for any other address. :: and
// ::1 keep their own verdicts.
func embeddedIPv4(addr netip.Addr) (netip.Addr, bool) {
	if !addr.Is6() {
		return netip.Addr{}, false
	}

	b := addr.As16()

	switch {
	case nat64WellKnown.Contains(addr),
		ipv4Compatible.Contains(addr) && !addr.IsUnspecified() && !addr.IsLoopback():
		return netip.AddrFrom4([4]byte(b[12:16])), true
	case sixToFour.Contains(addr):
		return netip.AddrFrom4([4]byte(b[2:6])), true
	}

	return netip.Addr{}, false
}

// Client is an http.Client that holds every request and redirect hop to the
// policy: GET or HEAD over http or https, no userinfo, Cookie or
// Authorization, no proxy, no cookie jar, at most MaxRedirects redirects.
// The caller sets the deadline through the request context.
func (p Policy) Client() *http.Client {
	return p.client(nil)
}

// BoundClient is Client for a fetch bound to one provider host: a redirect
// to another scheme, host or port, compared as canonicalHost writes them, is
// ErrBlockedRedirect, so a panel cannot send the relay elsewhere.
func (p Policy) BoundClient() *http.Client {
	return p.client(func(req *http.Request, via []*http.Request) error {
		if hostOf(req.URL) != hostOf(via[0].URL) {
			return ErrBlockedRedirect
		}

		return nil
	})
}

// client builds the policy's client; hop, when set, judges each redirect
// the hop count allows.
func (p Policy) client(hop func(req *http.Request, via []*http.Request) error) *http.Client {
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           p.dialContext,
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   handshakeTimeout,
		MaxIdleConns:          16,
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: time.Second,
	}

	return &http.Client{
		Transport: guard{next: transport},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > MaxRedirects {
				return ErrTooManyRedirects
			}

			if hop != nil {
				return hop(req, via)
			}

			return nil
		},
	}
}

// dialContext resolves address, refuses it when any of its addresses is
// denied, and connects to the checked addresses in turn. Refusing a mixed
// answer outright keeps a name that resolves both ways from reaching the
// private side on a retry.
func (p Policy) dialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}

	addrs, err := p.lookup(ctx, host)
	if err != nil {
		return nil, err
	}

	for _, addr := range addrs {
		if !p.Allows(addr) {
			return nil, ErrBlockedAddress
		}
	}

	dial := p.Dial
	if dial == nil {
		dial = (&net.Dialer{
			Timeout: dialTimeout,
			Control: p.control,
		}).DialContext
	}

	var last error

	for _, addr := range addrs {
		conn, err := dial(ctx, network, net.JoinHostPort(addr.Unmap().String(), port))
		if err == nil {
			return conn, nil
		}

		last = err
	}

	return nil, last
}

// lookup is host itself when it is an IP literal, else its resolved
// addresses.
func (p Policy) lookup(ctx context.Context, host string) ([]netip.Addr, error) {
	if addr, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{
			addr,
		}, nil
	}

	resolve := p.Resolve
	if resolve == nil {
		resolve = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
	}

	addrs, err := resolve(ctx, host)
	if err != nil {
		return nil, err
	}

	if len(addrs) == 0 {
		return nil, &net.DNSError{Err: "no addresses", Name: host, IsNotFound: true}
	}

	return addrs, nil
}

// control is the net.Dialer hook: it sees the address the socket is about to
// connect to, whatever resolved it.
func (p Policy) control(_, address string, _ syscall.RawConn) error {
	target, err := netip.ParseAddrPort(address)
	if err != nil || !p.Allows(target.Addr()) {
		return ErrBlockedAddress
	}

	return nil
}

// guard refuses, on the first request and on every redirect hop, what the
// relay never sends. Go adds an Authorization header for URL userinfo before
// the transport runs, so the header check covers that case too.
type guard struct {
	next http.RoundTripper
}

func (g guard) RoundTrip(req *http.Request) (*http.Response, error) {
	switch {
	case req.Method != http.MethodGet && req.Method != http.MethodHead,
		req.URL.Scheme != "http" && req.URL.Scheme != "https",
		req.URL.User != nil,
		req.Header.Get("Cookie") != "",
		req.Header.Get("Authorization") != "":
		if req.Body != nil {
			_ = req.Body.Close()
		}

		return nil, ErrRefusedRequest
	}

	return g.next.RoundTrip(req)
}
