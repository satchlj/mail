package publicnet

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"
)

// DialControl is a net.Dialer Control hook: it sees the resolved address a
// connection is about to use and may refuse it.
type DialControl func(network, address string, c syscall.RawConn) error

// ClientConfig describes an HTTP client for outbound fetches to public URLs
// (such as remote images, Web Push endpoints, or Google OAuth endpoints) from
// a host that may sit on a private network or tailnet.
type ClientConfig struct {
	Timeout       time.Duration
	CheckRedirect func(*http.Request, []*http.Request) error
	// Control replaces RefuseNonPublicAddress. Only tests should set it, to
	// reach an httptest server on loopback through an otherwise production client.
	Control    DialControl
	KeepAlives bool
}

// NewClient builds an http.Client with no proxy (a proxy would make the
// dialer's address check vacuous), no cookie jar, an overall timeout, and a
// dialer that refuses non-public addresses after DNS resolution.
func NewClient(cfg ClientConfig) *http.Client {
	control := cfg.Control
	if control == nil {
		control = RefuseNonPublicAddress
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, Control: control}
	return &http.Client{
		Transport: &http.Transport{
			Proxy:               nil,
			DialContext:         dialer.DialContext,
			TLSHandshakeTimeout: 10 * time.Second,
			DisableKeepAlives:   !cfg.KeepAlives,
			ForceAttemptHTTP2:   true,
		},
		Timeout:       cfg.Timeout,
		CheckRedirect: cfg.CheckRedirect,
	}
}

// blockedPrefixes are the non-public, transition, or reserved ranges that
// netip.Addr predicates do not cover.
var blockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),      // "this network"
	netip.MustParsePrefix("100.64.0.0/10"),  // CGNAT, which Tailscale addresses live in
	netip.MustParsePrefix("192.0.0.0/24"),   // IETF protocol assignments
	netip.MustParsePrefix("192.88.99.0/24"), // deprecated 6to4 relay anycast
	netip.MustParsePrefix("198.18.0.0/15"),  // benchmarking
	netip.MustParsePrefix("240.0.0.0/4"),    // reserved, including broadcast
	netip.MustParsePrefix("64:ff9b::/96"),   // NAT64, which can embed any IPv4 address
	netip.MustParsePrefix("64:ff9b:1::/48"), // local-use NAT64 (RFC 8215)
	netip.MustParsePrefix("2001::/32"),      // Teredo, which can embed IPv4 addresses
	netip.MustParsePrefix("2002::/16"),      // 6to4, which can embed any IPv4 address
	netip.MustParsePrefix("fec0::/10"),      // deprecated site-local
}

// RefuseNonPublicAddress is a net.Dialer Control hook that inspects the
// resolved IP address and refuses loopback, private, tailnet, link-local,
// NAT64/6to4/Teredo, multicast, and reserved addresses.
func RefuseNonPublicAddress(network, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return err
	}
	if !PublicAddress(ip) {
		return fmt.Errorf("refusing to connect to non-public address %s", ip)
	}
	return nil
}

// PublicAddress reports whether ip is a globally routable unicast address.
func PublicAddress(ip netip.Addr) bool {
	ip = ip.Unmap()
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	for _, prefix := range blockedPrefixes {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}
