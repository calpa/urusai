package netpolicy

import (
	"net"
	"net/netip"
	"testing"
)

func TestValidateHTTPURL(t *testing.T) {
	tests := []struct {
		name  string
		url   string
		valid bool
	}{
		{"http", "http://example.com", true},
		{"https with port", "https://example.com:443/path", true},
		{"public IPv6", "https://[2606:4700:4700::1111]/", true},
		{"uppercase scheme", "HTTPS://example.com", true},
		{"missing scheme", "example.com", false},
		{"ftp", "ftp://example.com", false},
		{"invalid extra scheme letter", "httpss://example.com", false},
		{"empty", "", false},
		{"missing host", "http:///path", false},
		{"userinfo", "http://user@example.com", false},
		{"nonnumeric port", "http://example.com:abc/", false},
		{"port too large", "http://example.com:65536/", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateHTTPURL(tt.url)
			if tt.valid && err != nil {
				t.Fatalf("ValidateHTTPURL(%q) returned unexpected error: %v", tt.url, err)
			}
			if !tt.valid && err == nil {
				t.Fatalf("ValidateHTTPURL(%q) unexpectedly succeeded", tt.url)
			}
		})
	}
}

func TestIsPublicAddr(t *testing.T) {
	tests := []struct {
		ip     string
		public bool
		label  string
	}{
		{"8.8.8.8", true, "public IPv4"},
		{"1.1.1.1", true, "public IPv4 alternate"},
		{"2606:4700:4700::1111", true, "public IPv6"},
		{"127.0.0.1", false, "IPv4 loopback"},
		{"::1", false, "IPv6 loopback"},
		{"10.0.0.1", false, "RFC1918 10/8"},
		{"172.16.0.1", false, "RFC1918 172.16/12"},
		{"192.168.1.1", false, "RFC1918 192.168/16"},
		{"0.0.0.0", false, "IPv4 unspecified"},
		{"::", false, "IPv6 unspecified"},
		{"100.64.0.1", false, "carrier-grade NAT"},
		{"169.254.169.254", false, "IPv4 link-local metadata"},
		{"fe80::1", false, "IPv6 link-local"},
		{"fc00::1", false, "IPv6 unique local"},
		{"ff02::1", false, "IPv6 multicast"},
		{"224.0.0.1", false, "IPv4 multicast"},
		{"255.255.255.255", false, "IPv4 limited broadcast"},
		{"198.18.0.1", false, "benchmarking range"},
		{"192.0.2.1", false, "documentation range"},
		{"198.51.100.1", false, "documentation range"},
		{"203.0.113.1", false, "documentation range"},
		{"2001:db8::1", false, "IPv6 documentation range"},
		{"64:ff9b::7f00:1", false, "NAT64 embedded loopback"},
		{"2002:7f00:1::1", false, "6to4 embedded loopback"},
		{"4000::1", false, "outside IPv6 global unicast allocation"},
	}

	for _, tt := range tests {
		t.Run(tt.label, func(t *testing.T) {
			addr := netip.MustParseAddr(tt.ip)
			if got := IsPublicAddr(addr); got != tt.public {
				t.Fatalf("IsPublicAddr(%s) = %v, want %v", tt.ip, got, tt.public)
			}
		})
	}
}

func TestIsPublicIPUnmapsIPv4MappedIPv6(t *testing.T) {
	if IsPublicIP(net.ParseIP("::ffff:127.0.0.1")) {
		t.Fatal("IPv4-mapped loopback must not be public")
	}
	if !IsPublicIP(net.ParseIP("::ffff:8.8.8.8")) {
		t.Fatal("IPv4-mapped public address should be public")
	}
}

func TestIsNonPublicIPLiteral(t *testing.T) {
	for _, host := range []string{"0.0.0.0", "127.0.0.1", "100.64.0.1", "169.254.169.254", "::1", "fe80::1"} {
		if !IsNonPublicIPLiteral(host) {
			t.Errorf("IsNonPublicIPLiteral(%q) = false, want true", host)
		}
	}
	if IsNonPublicIPLiteral("8.8.8.8") {
		t.Error("public IP literal must not be reported as non-public")
	}
	if IsNonPublicIPLiteral("example.com") {
		t.Error("hostname is not an IP literal")
	}
}
