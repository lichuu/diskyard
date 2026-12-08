package web

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// clientAddr is the client's address for log lines. Only when the
// connection's peer is one of TrustedProxies is X-Forwarded-For read:
// from its right-most entry leftwards, the first address that is not a
// trusted proxy is the client (each proxy appends the address it was
// reached from, so entries left of that one are whatever the client
// sent). When every entry is a trusted proxy, the left-most is the
// client. An entry that is not an address ends the walk at the last good
// one, and a trusted peer that sent no header is the client itself.
// Otherwise the headers are ignored and the peer ("host:port") is the
// client, as before trusted_proxies existed.
func (s *Server) clientAddr(r *http.Request) string {
	if len(s.TrustedProxies) == 0 {
		return r.RemoteAddr
	}
	peer, ok := parseHop(r.RemoteAddr)
	if !ok || !s.trusted(peer) {
		return r.RemoteAddr
	}
	var hops []string
	for _, h := range r.Header.Values("X-Forwarded-For") {
		hops = append(hops, strings.Split(h, ",")...)
	}
	client := peer
	for i := len(hops) - 1; i >= 0; i-- {
		a, ok := parseHop(hops[i])
		if !ok {
			break
		}
		client = a
		if !s.trusted(a) {
			break
		}
	}
	if client == peer && len(hops) == 0 {
		return r.RemoteAddr
	}
	return client.String()
}

func (s *Server) trusted(a netip.Addr) bool {
	for _, p := range s.TrustedProxies {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// parseHop reads one address as RemoteAddr or an X-Forwarded-For entry
// holds it: "192.0.2.1", "192.0.2.1:443", "2001:db8::1" or
// "[2001:db8::1]:443".
func parseHop(s string) (netip.Addr, bool) {
	s = strings.TrimSpace(s)
	if a, err := netip.ParseAddr(strings.Trim(s, "[]")); err == nil && a.Zone() == "" {
		return a.Unmap(), true
	}
	host, _, err := net.SplitHostPort(s)
	if err != nil {
		return netip.Addr{}, false
	}
	a, err := netip.ParseAddr(host)
	if err != nil || a.Zone() != "" {
		return netip.Addr{}, false
	}
	return a.Unmap(), true
}
