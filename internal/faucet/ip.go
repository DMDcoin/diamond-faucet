package faucet

import (
	"net"
	"net/netip"
	"strings"
)

// ipv6CooldownPrefixBits groups IPv6 addresses by /64 subnet so rotating SLAAC host suffixes share one cooldown key.
const ipv6CooldownPrefixBits = 64

// ExtractClientIPFromHeaders combines all X-Forwarded-For header field lines in wire order
// before extracting the client IP for the configured reverse proxy hop count.
func ExtractClientIPFromHeaders(proxyCount int, remoteAddr string, xffHeaders []string) string {
	return ExtractClientIP(proxyCount, remoteAddr, strings.Join(xffHeaders, ","))
}

func ExtractClientIP(proxyCount int, remoteAddr, xForwardedFor string) string {
	if proxyCount > 0 && xForwardedFor != "" {
		parts := strings.Split(xForwardedFor, ",")
		if len(parts) >= proxyCount {
			candidate := strings.TrimSpace(parts[len(parts)-proxyCount])
			if _, err := netip.ParseAddr(candidate); err == nil {
				return candidate
			}
		}
	}

	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return strings.TrimSpace(remoteAddr)
	}

	return host
}

func NormalizeIPKey(rawIP string) string {
	trimmed := strings.TrimSpace(rawIP)
	addr, err := netip.ParseAddr(trimmed)
	if err != nil {
		return trimmed
	}

	addr = addr.Unmap()
	if addr.Is4() {
		return addr.String()
	}

	return netip.PrefixFrom(addr, ipv6CooldownPrefixBits).Masked().String()
}
