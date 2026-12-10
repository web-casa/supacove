// Package netguard centralizes the SSRF dial boundary for every outbound
// request supacove makes on behalf of configuration (webhooks, heartbeat,
// object storage, source databases).
// Link-local targets are always refused; cloud metadata endpoints
// (169.254.169.254, fd00:ec2::254, 100.100.100.200, metadata.google.internal)
// and IPv6-embedded encodings (NAT64/RFC 6052, IPv4-compatible/translated,
// 6to4) of forbidden IPv4 targets are refused too. Private and loopback ranges
// stay allowed on purpose: LAN self-hosted MinIO, databases, and receivers are
// supported configurations.
package netguard

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"syscall"
)

var (
	// awsIMDSv6 is the EC2 IPv6 metadata endpoint.
	awsIMDSv6 = netip.MustParseAddr("fd00:ec2::254")
	// aliyunIMDSv4 is the Alibaba Cloud metadata endpoint.
	aliyunIMDSv4 = netip.MustParseAddr("100.100.100.200")

	// Well-known NAT64 prefix (RFC 6052, /96) and local-use NAT64 prefix (RFC 8215, /48).
	nat64WellKnown = netip.MustParsePrefix("64:ff9b::/96")
	nat64Local     = netip.MustParsePrefix("64:ff9b:1::/48")
	prefix6to4     = netip.MustParsePrefix("2002::/16")
)

// Check refuses ip when it is empty/invalid, a link-local address, a cloud
// metadata endpoint, or an IPv6 transition encoding of a forbidden IPv4 target.
func Check(ip net.IP) error {
	if len(ip) == 0 {
		return errors.New("empty destination IP is not allowed")
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return fmt.Errorf("invalid destination IP %q is not allowed", ip.String())
	}
	return CheckAddr(addr)
}

// CheckAddr is the netip.Addr equivalent of Check.
func CheckAddr(addr netip.Addr) error {
	if !addr.IsValid() {
		return errors.New("invalid destination IP is not allowed")
	}
	// Strip zone for comparison while keeping link-local checks intact.
	clean := addr.WithZone("").Unmap()
	if clean.IsLinkLocalUnicast() || clean.IsLinkLocalMulticast() {
		return fmt.Errorf("link-local destination %s is not allowed", addr)
	}
	if clean == awsIMDSv6 || clean == aliyunIMDSv4 {
		return fmt.Errorf("cloud metadata endpoint %s is not allowed", addr)
	}
	for _, v4 := range embeddedIPv4s(clean) {
		if v4.IsLinkLocalUnicast() || v4.IsLinkLocalMulticast() || v4 == aliyunIMDSv4 {
			return fmt.Errorf("IPv6-embedded forbidden destination %s (embeds %s) is not allowed", addr, v4)
		}
	}
	return nil
}

// CheckHost validates a literal host (hostname or IP literal, with optional
// IPv6 brackets and trailing DNS dot) before dialing.
func CheckHost(host string) error {
	h := strings.TrimSpace(host)
	h = strings.TrimPrefix(h, "[")
	h = strings.TrimSuffix(h, "]")
	h = strings.TrimRight(h, ".")
	lower := strings.ToLower(h)
	switch lower {
	case "metadata.google.internal", "metadata.goog":
		return fmt.Errorf("cloud metadata host %q is not allowed", host)
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		return CheckAddr(addr)
	}
	return nil
}

// DialControl is a net.Dialer.Control hook that refuses forbidden resolved
// addresses fail-closed without performing any DNS lookups.
func DialControl(_ string, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("netguard: invalid dial address %q: %w", address, err)
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("netguard: unparseable dial IP %q: %w", host, err)
	}
	return CheckAddr(addr)
}

// embeddedIPv4s extracts any IPv4 addresses carried inside IPv6 transition
// formats (NAT64 RFC 6052 / RFC 8215, IPv4-compatible, IPv4-translated, 6to4).
// For 64:ff9b:1::/48, both RFC 6052 prefix positions (/48, /56, /64) AND the
// low-32-bit heuristic are checked so neither compliant nor non-compliant
// local NAT64 encodings bypass the guard.
func embeddedIPv4s(addr netip.Addr) []netip.Addr {
	if !addr.Is6() {
		return nil
	}
	b := addr.As16()
	var out []netip.Addr

	if nat64WellKnown.Contains(addr) {
		out = append(out, netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]}))
	}
	if nat64Local.Contains(addr) {
		// RFC 6052 /48: bits 48..63 + 72..87 (skipping u-byte at b[8])
		out = append(out, netip.AddrFrom4([4]byte{b[6], b[7], b[9], b[10]}))
		// RFC 6052 /56: bits 56..63 + 72..95
		out = append(out, netip.AddrFrom4([4]byte{b[7], b[9], b[10], b[11]}))
		// RFC 6052 /64: bits 72..103
		out = append(out, netip.AddrFrom4([4]byte{b[9], b[10], b[11], b[12]}))
		// Low 32 bits (/96-style local NAT64)
		out = append(out, netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]}))
	}
	if prefix6to4.Contains(addr) {
		out = append(out, netip.AddrFrom4([4]byte{b[2], b[3], b[4], b[5]}))
	}
	// IPv4-compatible ::a.b.c.d (deprecated RFC 4291; exclude :: and ::1)
	if isAllZero(b[:12]) && (b[12] != 0 || b[13] != 0 || b[14] != 0 || (b[15] != 0 && b[15] != 1)) {
		out = append(out, netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]}))
	}
	// IPv4-translated ::ffff:0:a.b.c.d (RFC 2765)
	if isAllZero(b[:8]) && b[8] == 0xff && b[9] == 0xff && b[10] == 0 && b[11] == 0 {
		out = append(out, netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]}))
	}
	return out
}

func isAllZero(bs []byte) bool {
	for _, x := range bs {
		if x != 0 {
			return false
		}
	}
	return true
}
