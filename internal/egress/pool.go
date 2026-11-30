package egress

import (
	"encoding/binary"
	"fmt"
	"math/rand"
	"net"
	"sync"
	"time"

	protocoltypes "github.com/qinyongliang/linksphere/internal/protocol/types"
)

// Allocation is one IPv6 address chosen for an outbound connection.
type Allocation struct {
	IP      net.IP
	Index   int
	Rotated bool
	// ProvisionError explains why the address cannot be used locally. The dialer
	// rejects the connection instead of sending from a source that cannot
	// receive the reply.
	ProvisionError string
}

// pool allocates source addresses from a contiguous IPv6 range that starts at
// pool_start and holds pool_size addresses.
type pool struct {
	mu            sync.Mutex
	base          net.IP
	size          int
	strategy      string
	last          int
	rng           *rand.Rand
	iface         string
	prefixChecked time.Time
	prefixErr     string
}

// prefixRefreshInterval bounds how often an interface-backed pool re-reads the
// interface. A PPPoE reconnect can change the delegated prefix while a tunnel is
// running, so the prefix must not be captured only once at construction.
const prefixRefreshInterval = 10 * time.Second

func newPool(spec protocoltypes.EgressSpec) *pool {
	var base net.IP
	if ip := net.ParseIP(spec.PoolStart); ip != nil {
		// Keep the full 128 bits: the pool lives inside a routable prefix, so the
		// upper half must survive allocation.
		base = append(net.IP(nil), ip.To16()...)
	}
	if base == nil {
		base = make(net.IP, 16)
	}
	size := spec.PoolSize
	if size < 1 {
		size = 1
	}
	seed := int64(binary.BigEndian.Uint64(base[8:])) ^ int64(size)<<17 ^ 0x2545F4914F6CDD1D
	return &pool{
		base:     base,
		size:     size,
		strategy: spec.PoolMode,
		rng:      rand.New(rand.NewSource(seed)),
		iface:    spec.Interface,
	}
}

// Next returns the next allocation. Rotate chooses a random member each time;
// sticky advances from the previous address by a random increment.
func (p *pool) Next() Allocation {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refreshPrefixLocked()
	index := p.rng.Intn(p.size)
	rotated := true
	if p.strategy == protocoltypes.EgressPoolSticky {
		step := 1
		if p.size > 1 {
			step += p.rng.Intn(p.size)
		}
		index = (p.last + step) % p.size
		rotated = false
	}
	p.last = index
	ip := append(net.IP(nil), p.base...)
	low := binary.BigEndian.Uint64(ip[8:])
	next := low + uint64(index)
	binary.BigEndian.PutUint64(ip[8:], next)
	if next < low {
		// Carry into the upper half when the pool crosses a /64 boundary.
		high := binary.BigEndian.Uint64(ip[0:8]) + 1
		binary.BigEndian.PutUint64(ip[0:8], high)
	}
	// Assign the address to the pool device so replies are delivered to this
	// machine. A failure is surfaced to the dialer so it can reject the
	// connection rather than send from an address that cannot receive.
	allocation := Allocation{IP: ip, Index: index, Rotated: rotated}
	if p.prefixErr != "" {
		allocation.ProvisionError = p.prefixErr
		return allocation
	}
	if err := provisionAddress(ip); err != nil {
		allocation.ProvisionError = err.Error()
	}
	return allocation
}

// refreshPrefixLocked rebases an interface-backed pool onto the interface's
// current IPv6 prefix. The bits below the prefix length are kept from
// pool_start, so a rotating pool survives a delegated-prefix change instead of
// sending from an address the upstream no longer routes back.
func (p *pool) refreshPrefixLocked() {
	if p.iface == "" {
		return
	}
	now := time.Now()
	if !p.prefixChecked.IsZero() && now.Sub(p.prefixChecked) < prefixRefreshInterval {
		return
	}
	p.prefixChecked = now
	addresses, err := interfaceIPv6Addresses(p.iface)
	if err != nil {
		p.prefixErr = fmt.Sprintf("interface %s: %v", p.iface, err)
		p.prefixChecked = time.Time{}
		return
	}
	prefix := preferredIPv6Prefix(addresses)
	if prefix == nil {
		prefix = interfaceIPv6DelegatedPrefix(p.iface)
	} else if ones, _ := prefix.Mask.Size(); ones == 64 {
		// A /64 address on a DHCPv6-PD uplink is often only the WAN link
		// subnet. If the same interface also carries a delegated route, use
		// that block so the pool offset can select a usable /64 inside it.
		if delegated := interfaceIPv6DelegatedPrefix(p.iface); delegated != nil {
			prefix = delegated
		}
	}
	if prefix == nil {
		prefix = interfaceIPv6RoutePrefix(p.iface)
	}
	if prefix == nil {
		if len(addresses) == 0 {
			p.prefixErr = fmt.Sprintf("interface %s has no global IPv6 address", p.iface)
		} else {
			p.prefixErr = fmt.Sprintf("interface %s has no routed IPv6 prefix; pin the interface that carries the delegated prefix", p.iface)
		}
		p.prefixChecked = time.Time{}
		return
	}
	p.prefixErr = ""
	p.base = rebasePoolPrefix(p.base, prefix)
}

// preferredIPv6Prefix picks the most specific subnet prefix an interface can
// allocate from. /64 is preferred when present; a delegated /56 or /60 is also
// accepted, and the pool offset then selects the /64 inside it. A /128 address
// has no usable subnet; the route fallback handles point-to-point links.
func preferredIPv6Prefix(addresses []interfaceIPv6Address) *net.IPNet {
	var best *net.IPNet
	bestOnes := 0
	for _, address := range addresses {
		ones, bits := address.Net.Mask.Size()
		if bits != 128 || ones <= 0 || ones > 64 {
			continue
		}
		if best == nil || ones > bestOnes {
			best = address.Net
			bestOnes = ones
		}
	}
	return best
}

// rebasePoolPrefix replaces the network bits of base with prefix while keeping
// the remaining bits (the pool offset and member index) unchanged. The prefix
// length is taken from the interface or route, never assumed to be /64.
func rebasePoolPrefix(base net.IP, prefix *net.IPNet) net.IP {
	base = base.To16()
	if base == nil || prefix == nil {
		return base
	}
	ones, bits := prefix.Mask.Size()
	network := prefix.IP.To16()
	if bits != 128 || ones <= 0 || ones > 128 || network == nil {
		return base
	}
	out := append(net.IP(nil), base...)
	for i := 0; i < ones/8; i++ {
		out[i] = network[i]
	}
	if rem := ones % 8; rem != 0 {
		index := ones / 8
		mask := byte(0xff << (8 - rem))
		out[index] = (network[index] & mask) | (out[index] & ^mask)
	}
	return out
}

// Size exposes the configured member count.
func (p *pool) Size() int { return p.size }

// Last returns the most recently allocated index.
func (p *pool) Last() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.last
}
