//go:build linux

package egress

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
)

// poolDevice is the dummy interface that carries allocated IPv6 addresses. A
// dummy device keeps the host routing and existing connectivity untouched: the
// addresses exist only so the kernel accepts replies for them.
const poolDevice = "lsv6pool"

var provisionMu sync.Mutex
var provisioned = map[string]bool{}

// provisionAddress assigns one pool address to the dummy interface. It is a
// no-op for an address that already exists on any local interface (which is how
// a host-side pre-provisioning service can supply the pool). A failure is
// returned to the dialer so it can reject the connection instead of sending
// from a source address that can never receive the reply.
func provisionAddress(ip net.IP) error {
	if addressAssigned(ip) {
		provisionMu.Lock()
		provisioned[ip.String()] = true
		provisionMu.Unlock()
		return nil
	}
	if os.Geteuid() != 0 {
		return fmt.Errorf("address allocation requires root or CAP_NET_ADMIN")
	}
	key := ip.String()
	provisionMu.Lock()
	defer provisionMu.Unlock()
	if provisioned[key] {
		// The cache can outlive the address when a prefix change or an external
		// cleanup removes it; re-add it instead of binding a dead source.
		delete(provisioned, key)
	}
	if err := ensurePoolDevice(); err != nil {
		return err
	}
	// BusyBox ip (used by the Alpine server image) does not understand nodad.
	// DAD is disabled on the pool device below, so the plain form is enough.
	cmd := exec.Command("ip", "-6", "addr", "add", key+"/128", "dev", poolDevice)
	output, err := cmd.CombinedOutput()
	if err != nil && !strings.Contains(string(output), "File exists") && !strings.Contains(string(output), "already exists") {
		return fmt.Errorf("assign %s: %v: %s (the exit service needs CAP_NET_ADMIN, or the address must already be assigned)", key, err, strings.TrimSpace(string(output)))
	}
	provisioned[key] = true
	return nil
}

// addressAssigned reports whether the address already exists on any interface.
// It lets a pool work when an operator or host-side service pre-provisions the
// addresses, and it avoids treating "File exists" as a failure.
func addressAssigned(ip net.IP) bool {
	interfaces, err := net.Interfaces()
	if err != nil {
		return false
	}
	for _, iface := range interfaces {
		addresses, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, address := range addresses {
			parsed, _, err := net.ParseCIDR(address.String())
			if err == nil && parsed.Equal(ip) {
				return true
			}
		}
	}
	return false
}

// ensurePoolDevice creates the pool dummy interface once.
func ensurePoolDevice() error {
	if _, err := net.InterfaceByName(poolDevice); err != nil {
		if output, err := exec.Command("ip", "link", "add", poolDevice, "type", "dummy").CombinedOutput(); err != nil {
			return fmt.Errorf("create %s: %v: %s (the exit service needs CAP_NET_ADMIN)", poolDevice, err, strings.TrimSpace(string(output)))
		}
		if output, err := exec.Command("ip", "link", "set", poolDevice, "up").CombinedOutput(); err != nil {
			return fmt.Errorf("bring up %s: %v: %s", poolDevice, err, strings.TrimSpace(string(output)))
		}
	}
	// A dummy link has no peer to answer DAD, so keep addresses immediately
	// usable even when the host's ip binary has no nodad option.
	_ = os.WriteFile("/proc/sys/net/ipv6/conf/"+poolDevice+"/dad_transmits", []byte("0\n"), 0o644)
	return nil
}
