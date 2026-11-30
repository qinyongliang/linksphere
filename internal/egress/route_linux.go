//go:build linux

package egress

import (
	"net"
	"os"
)

// interfaceIPv6RoutePrefix returns the most specific non-default IPv6 prefix
// routed through iface. It covers point-to-point links whose address is a /128
// while the usable prefix arrives as a route, such as DHCPv6-PD.
func interfaceIPv6RoutePrefix(iface string) *net.IPNet {
	return parseIPv6RouteFile(iface, 64)
}

// interfaceIPv6DelegatedPrefix returns a route shorter than /64, which is the
// delegated block on links whose /64 address is only the WAN link subnet.
func interfaceIPv6DelegatedPrefix(iface string) *net.IPNet {
	return parseIPv6RouteFile(iface, 63)
}

func parseIPv6RouteFile(iface string, maxOnes int) *net.IPNet {
	file, err := os.Open("/proc/net/ipv6_route")
	if err != nil {
		return nil
	}
	defer file.Close()
	return parseIPv6RoutePrefix(file, iface, maxOnes)
}
