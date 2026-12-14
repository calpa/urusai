// Package netpolicy contains URL and IP policy helpers for safe outbound crawling.
package netpolicy

import (
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

var ipv6GlobalUnicastPrefix = mustPrefix("2000::/3")

var nonPublicIPv4Prefixes = []netip.Prefix{
	mustPrefix("0.0.0.0/8"),       // this-network addresses, RFC 1122
	mustPrefix("100.64.0.0/10"),   // carrier-grade NAT, RFC 6598
	mustPrefix("169.254.0.0/16"),  // link-local, RFC 3927
	mustPrefix("192.0.0.0/24"),    // IETF protocol assignments, RFC 6890
	mustPrefix("192.0.2.0/24"),    // documentation, RFC 5737
	mustPrefix("192.88.99.0/24"),  // deprecated 6to4 relay anycast, RFC 7526
	mustPrefix("198.18.0.0/15"),   // benchmarking, RFC 2544
	mustPrefix("198.51.100.0/24"), // documentation, RFC 5737
	mustPrefix("203.0.113.0/24"),  // documentation, RFC 5737
	mustPrefix("224.0.0.0/4"),     // multicast, RFC 5771
	mustPrefix("240.0.0.0/4"),     // reserved, including limited broadcast
}

var nonPublicIPv6Prefixes = []netip.Prefix{
	mustPrefix("64:ff9b::/96"),  // NAT64 translation, RFC 6052
	mustPrefix("100::/64"),      // discard-only, RFC 6666
	mustPrefix("2001::/32"),     // Teredo tunneling, RFC 4380
	mustPrefix("2001:db8::/32"), // documentation, RFC 3849
	mustPrefix("2002::/16"),     // 6to4 tunneling, RFC 3056
	mustPrefix("fec0::/10"),     // deprecated site-local, RFC 3879
}

func mustPrefix(value string) netip.Prefix {
	prefix, err := netip.ParsePrefix(value)
	if err != nil {
		panic(fmt.Sprintf("invalid built-in prefix %q: %v", value, err))
	}
	return prefix.Masked()
}

// ValidateHTTPURL validates that raw is an absolute HTTP(S) URL with a usable
// host and port. It is deliberately a syntactic check; network-layer policy is
// enforced when connections are dialed.
func ValidateHTTPURL(raw string) error {
	if raw == "" {
		return fmt.Errorf("URL is empty")
	}

	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("parse URL: %w", err)
	}
	if !u.IsAbs() {
		return fmt.Errorf("URL must be absolute")
	}
	if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
		return fmt.Errorf("unsupported URL scheme %q", u.Scheme)
	}
	if u.Hostname() == "" {
		return fmt.Errorf("URL must include a host")
	}
	if u.User != nil {
		return fmt.Errorf("userinfo is not allowed in crawl URLs")
	}

	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return fmt.Errorf("invalid port %q", port)
		}
	}
	return nil
}

// IsPublicAddr reports whether addr is suitable for outbound Internet crawling.
// It intentionally uses an allowlist-style public-unicast policy instead of a
// small private-address blocklist. Documentation and other non-routable ranges
// are rejected as well because they cannot represent normal public web content.
func IsPublicAddr(addr netip.Addr) bool {
	if !addr.IsValid() {
		return false
	}
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.IsMulticast() || addr.IsLoopback() || addr.IsUnspecified() || addr.IsLinkLocalUnicast() {
		return false
	}

	if addr.Is4() {
		for _, prefix := range nonPublicIPv4Prefixes {
			if prefix.Contains(addr) {
				return false
			}
		}
		return true
	}

	if !ipv6GlobalUnicastPrefix.Contains(addr) {
		return false
	}
	for _, prefix := range nonPublicIPv6Prefixes {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

// IsPublicIP is the net.IP form of IsPublicAddr.
func IsPublicIP(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	return ok && IsPublicAddr(addr)
}

// IsNonPublicIPLiteral reports whether host is an IP literal outside the
// public-unicast allowlist. Non-literal hostnames return false; they are
// resolved and validated by the secure dialer instead.
func IsNonPublicIPLiteral(host string) bool {
	addr, err := netip.ParseAddr(host)
	return err == nil && !IsPublicAddr(addr)
}
