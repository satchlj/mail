package mailapi

import (
	"net/http"
	"net/netip"
	"syscall"
	"time"

	"github.com/satchlj/mail/internal/publicnet"
)

// dialControl is a net.Dialer Control hook: it sees the resolved address a
// connection is about to use and may refuse it.
type dialControl = publicnet.DialControl

// publicClientConfig describes a client for URLs a stranger chose (a mail
// sender), fetched from a host on a private network and a tailnet.
type publicClientConfig struct {
	Timeout       time.Duration
	CheckRedirect func(*http.Request, []*http.Request) error
	// Control replaces refuseNonPublicAddress. Only tests set it, to reach an
	// httptest server on loopback through an otherwise production client.
	Control    dialControl
	KeepAlives bool
}

func newPublicClient(cfg publicClientConfig) *http.Client {
	return publicnet.NewClient(publicnet.ClientConfig{
		Timeout:       cfg.Timeout,
		CheckRedirect: cfg.CheckRedirect,
		Control:       cfg.Control,
		KeepAlives:    cfg.KeepAlives,
	})
}

func refuseNonPublicAddress(network, address string, c syscall.RawConn) error {
	return publicnet.RefuseNonPublicAddress(network, address, c)
}

func publicAddress(ip netip.Addr) bool {
	return publicnet.PublicAddress(ip)
}
