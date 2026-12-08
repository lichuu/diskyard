package system

import (
	"fmt"
	"net/netip"
)

// ParseTrustedProxies reads trusted_proxies: each entry is an address
// ("127.0.0.1", "::1") or a network ("192.0.2.0/24"). An IPv4 address
// written as IPv6 ("::ffff:192.0.2.1") is taken as the IPv4 address.
func ParseTrustedProxies(list []string) ([]netip.Prefix, error) {
	out := make([]netip.Prefix, 0, len(list))
	for _, s := range list {
		if p, err := netip.ParsePrefix(s); err == nil {
			if p.Addr().Is4In6() && p.Bits() >= 96 {
				p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
			}
			out = append(out, p.Masked())
			continue
		}
		a, err := netip.ParseAddr(s)
		if err != nil || a.Zone() != "" {
			return nil, fmt.Errorf("config: trusted_proxies entry %q is not an address or a network such as 192.0.2.0/24", s)
		}
		a = a.Unmap()
		out = append(out, netip.PrefixFrom(a, a.BitLen()))
	}
	return out, nil
}
