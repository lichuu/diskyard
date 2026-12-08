package web

import (
	"net/http/httptest"
	"testing"

	"diskyard/internal/system"
)

func TestClientAddr(t *testing.T) {
	trusted, err := system.ParseTrustedProxies([]string{"127.0.0.1", "192.0.2.0/28", "::1"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, peer string
		xff        []string
		trusted    bool
		want       string
	}{
		{"no list: headers ignored", "127.0.0.1:5000", []string{"198.51.100.7"}, false, "127.0.0.1:5000"},
		{"peer not trusted: headers ignored", "198.51.100.9:5000", []string{"203.0.113.1"}, true, "198.51.100.9:5000"},
		{"trusted peer, one hop", "127.0.0.1:5000", []string{"198.51.100.7"}, true, "198.51.100.7"},
		{"a forged entry on the left is skipped", "127.0.0.1:5000", []string{"203.0.113.66, 198.51.100.7"}, true, "198.51.100.7"},
		{"two trusted proxies", "127.0.0.1:5000", []string{"203.0.113.66, 198.51.100.7, 192.0.2.3"}, true, "198.51.100.7"},
		{"headers repeated", "127.0.0.1:5000", []string{"203.0.113.66", "198.51.100.7"}, true, "198.51.100.7"},
		{"all trusted: the left-most", "127.0.0.1:5000", []string{"192.0.2.4, 192.0.2.3"}, true, "192.0.2.4"},
		{"IPv6 peer and client with port", "[::1]:5000", []string{"[2001:db8::5]:4711"}, true, "2001:db8::5"},
		{"IPv4 written as IPv6", "[::ffff:127.0.0.1]:5000", []string{"198.51.100.7"}, true, "198.51.100.7"},
		{"garbage stops the walk", "127.0.0.1:5000", []string{"198.51.100.7, nonsense, 192.0.2.3"}, true, "192.0.2.3"},
		{"trusted peer without the header", "127.0.0.1:5000", nil, true, "127.0.0.1:5000"},
	} {
		s := &Server{}
		if tc.trusted {
			s.TrustedProxies = trusted
		}
		r := httptest.NewRequest("POST", "/api/login", nil)
		r.RemoteAddr = tc.peer
		for _, h := range tc.xff {
			r.Header.Add("X-Forwarded-For", h)
		}
		r.Header.Set("Forwarded", "for=203.0.113.99")
		if got := s.clientAddr(r); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestParseTrustedProxies(t *testing.T) {
	for _, bad := range []string{"", "proxy.example.com", "192.0.2.0/33", "fe80::1%eth0"} {
		if _, err := system.ParseTrustedProxies([]string{bad}); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	got, err := system.ParseTrustedProxies([]string{"192.0.2.9/24", "::ffff:192.0.2.1", "2001:db8::/32"})
	if err != nil || len(got) != 3 || got[0].String() != "192.0.2.0/24" || got[1].String() != "192.0.2.1/32" {
		t.Fatalf("%v %v", got, err)
	}
}
