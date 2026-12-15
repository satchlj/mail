package publicnet

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"
)

func TestPublicAddress(t *testing.T) {
	cases := []struct {
		ip   string
		want bool
	}{
		{"8.8.8.8", true},
		{"1.1.1.1", true},
		{"2606:4700:4700::1111", true},
		{"127.0.0.1", false},
		{"::1", false},
		{"::ffff:127.0.0.1", false},
		{"10.0.0.1", false},
		{"172.16.0.1", false},
		{"192.168.1.1", false},
		{"169.254.169.254", false},
		{"100.64.0.1", false},
		{"100.100.100.100", false},
		{"0.0.0.0", false},
		{"192.0.0.1", false},
		{"192.88.99.1", false},
		{"198.18.0.1", false},
		{"240.0.0.1", false},
		{"255.255.255.255", false},
		{"fe80::1", false},
		{"fc00::1", false},
		{"fd7a:115c:a1e0::1", false},
		{"64:ff9b::127.0.0.1", false},
		{"64:ff9b:1::1", false},
		{"2001::1", false},
		{"2002:7f00:0001::1", false},
		{"fec0::1", false},
	}
	for _, tc := range cases {
		ip := netip.MustParseAddr(tc.ip)
		if got := PublicAddress(ip); got != tc.want {
			t.Errorf("PublicAddress(%s) = %v, want %v", tc.ip, got, tc.want)
		}
	}
}

func TestNewClientRefusesLoopback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := NewClient(ClientConfig{Timeout: 2 * time.Second})
	resp, err := client.Get(srv.URL)
	if err == nil {
		resp.Body.Close()
		t.Fatalf("expected loopback request to be refused")
	}
}
