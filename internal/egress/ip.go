package egress

import "net/netip"

var (
	ipv6GlobalUnicast = netip.MustParsePrefix("2000::/3")
	deniedPrefixes    = []netip.Prefix{
		// IPv4 special-use / non-public ranges (RFC 6890).
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("127.0.0.0/8"),
		netip.MustParsePrefix("169.254.0.0/16"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.0.0.0/24"),
		netip.MustParsePrefix("192.0.2.0/24"),
		netip.MustParsePrefix("192.168.0.0/16"),
		netip.MustParsePrefix("198.18.0.0/15"),
		netip.MustParsePrefix("198.51.100.0/24"),
		netip.MustParsePrefix("203.0.113.0/24"),
		netip.MustParsePrefix("224.0.0.0/4"),
		netip.MustParsePrefix("240.0.0.0/4"),

		// IPv6 special-use, tunneling, NAT64, ULA, link-local, deprecated site-local, and multicast ranges.
		netip.MustParsePrefix("::/128"),
		netip.MustParsePrefix("::1/128"),
		netip.MustParsePrefix("::ffff:0:0/96"),
		netip.MustParsePrefix("::ffff:0:0:0/96"),
		netip.MustParsePrefix("64:ff9b::/96"),
		netip.MustParsePrefix("64:ff9b:1::/48"),
		netip.MustParsePrefix("100::/64"),
		netip.MustParsePrefix("2001::/32"),    // Teredo
		netip.MustParsePrefix("2001:2::/48"),  // Benchmarking
		netip.MustParsePrefix("2001:10::/28"), // ORCHID
		netip.MustParsePrefix("2001:20::/28"), // ORCHIDv2
		netip.MustParsePrefix("2001:db8::/32"),
		netip.MustParsePrefix("2002::/16"), // 6to4
		netip.MustParsePrefix("3fff::/20"), // RFC 9637 documentation
		netip.MustParsePrefix("fc00::/7"),
		netip.MustParsePrefix("fe80::/10"),
		netip.MustParsePrefix("fec0::/10"), // Deprecated site-local
		netip.MustParsePrefix("ff00::/8"),
	}
)

// IsPublicIP parses value and reports whether it is a globally routable public unicast IP.
func IsPublicIP(value string) bool {
	addr, err := netip.ParseAddr(value)
	if err != nil {
		return false
	}
	return IsPublicAddr(addr)
}

// IsPublicAddr reports whether addr is a globally routable public unicast IP.
func IsPublicAddr(addr netip.Addr) bool {
	if !addr.IsValid() || addr.Zone() != "" {
		return false
	}
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.IsMulticast() || addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsUnspecified() {
		return false
	}
	if addr.Is6() && !ipv6GlobalUnicast.Contains(addr) {
		return false
	}
	for _, prefix := range deniedPrefixes {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}
