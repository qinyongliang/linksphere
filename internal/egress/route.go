package egress

import (
	"bufio"
	"encoding/hex"
	"io"
	"net"
	"strconv"
	"strings"
)

// parseIPv6RoutePrefix reads the Linux /proc/net/ipv6_route format and returns
// the most specific non-default prefix routed through iface. The format is one
// route per line: destination (32 hex chars), destination prefix length (hex),
// source, source prefix length, next hop, metric, refcount, use, flags, iface.
// maxOnes narrows the result to a delegated block (63) or any subnet (64).
func parseIPv6RoutePrefix(reader io.Reader, iface string, maxOnes int) *net.IPNet {
	var best *net.IPNet
	bestOnes := 0
	scanner := bufio.NewScanner(reader)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 10 || fields[9] != iface {
			continue
		}
		ones, err := strconv.ParseUint(fields[1], 16, 8)
		if err != nil || ones == 0 || int(ones) > maxOnes {
			continue
		}
		raw, err := hex.DecodeString(fields[0])
		if err != nil || len(raw) != net.IPv6len {
			continue
		}
		if !isGlobalIPv6(net.IP(raw)) {
			continue
		}
		if best != nil && int(ones) <= bestOnes {
			continue
		}
		mask := net.CIDRMask(int(ones), 128)
		best = &net.IPNet{IP: net.IP(raw).Mask(mask), Mask: mask}
		bestOnes = int(ones)
	}
	return best
}
