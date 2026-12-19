// Package meshcidr validates the cluster's mesh address range and finds
// where it collides with the networks a host really uses.
//
// The mesh sends everything inside the range into its tunnel, not only the /24
// each node owns, so a range that overlaps a real network cuts containers off
// from it. Checking the range against the host's interfaces and routes is what
// catches that.
package meshcidr

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strings"
)

const (
	// Default is the range a new cluster gets. It is ordinary private address
	// space (so software that treats only RFC 1918 as private still does), and
	// near the top of 172.16.0.0/12, which Docker reaches last. Tailscale, the
	// previous default's neighbour, hands out addresses from 100.64.0.0/10.
	Default = "172.29.0.0/16"

	// Legacy is the range clusters used before the range became settable. A
	// cluster that never stored one still means this, so replaying an old log
	// allocates exactly the subnets it did.
	Legacy = "100.64.0.0/10"
)

// The range must hold at least one per-node /24, and not so much of the address
// space that it swallows real networks.
const (
	MinBits = 10
	MaxBits = 24
)

// Parse checks a range the way an operator is allowed to set it and returns it
// in canonical form.
func Parse(cidr string) (netip.Prefix, error) {
	p, err := netip.ParsePrefix(strings.TrimSpace(cidr))
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("mesh range %q: %w; use a form like %s", cidr, err, Default)
	}
	p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits())
	if !p.Addr().Is4() {
		return netip.Prefix{}, fmt.Errorf("mesh range %q must be IPv4", cidr)
	}
	if p != p.Masked() {
		return netip.Prefix{}, fmt.Errorf("mesh range %q has host bits set; did you mean %s?", cidr, p.Masked())
	}
	if p.Bits() > MaxBits {
		return netip.Prefix{}, fmt.Errorf("mesh range %q is too small: each node needs a /24, so use /%d or larger", cidr, MaxBits)
	}
	if p.Bits() < MinBits {
		return netip.Prefix{}, fmt.Errorf("mesh range %q is too large: it would route that much address space into the mesh; use /%d or smaller", cidr, MinBits)
	}
	if name := reserved(p); name != "" {
		return netip.Prefix{}, fmt.Errorf("mesh range %q overlaps %s and cannot be used", cidr, name)
	}
	return p, nil
}

// reserved names the special-purpose block p touches, or "".
func reserved(p netip.Prefix) string {
	for _, r := range []struct{ name, cidr string }{
		{"this-network (0.0.0.0/8)", "0.0.0.0/8"},
		{"loopback (127.0.0.0/8)", "127.0.0.0/8"},
		{"link-local (169.254.0.0/16)", "169.254.0.0/16"},
		{"multicast (224.0.0.0/4)", "224.0.0.0/4"},
		{"reserved (240.0.0.0/4)", "240.0.0.0/4"},
	} {
		if p.Overlaps(netip.MustParsePrefix(r.cidr)) {
			return r.name
		}
	}
	return ""
}

// HostNet is one network a host really uses.
type HostNet struct {
	What   string // `interface "eth0"` or `route via tun0`
	Prefix netip.Prefix
}

func (h HostNet) String() string { return fmt.Sprintf("%s is on %s", h.What, h.Prefix) }

// Conflicts returns the host networks that overlap p.
func Conflicts(p netip.Prefix, nets []HostNet) []HostNet {
	var out []HostNet
	for _, n := range nets {
		if p.Overlaps(n.Prefix) {
			out = append(out, n)
		}
	}
	return out
}

// HostNets lists this host's IPv4 interface subnets and routes. It needs no
// privileges. The default route and loopback are left out, since every range
// "overlaps" the default route.
func HostNets() ([]HostNet, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var nets []HostNet
	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok || ipn.IP.To4() == nil || ipn.IP.IsLoopback() {
				continue
			}
			if p, ok := toPrefix(ipn.IP, ipn.Mask); ok {
				nets = append(nets, HostNet{What: fmt.Sprintf("interface %q", iface.Name), Prefix: p})
			}
		}
	}
	routes, err := readRoutes("/proc/net/route")
	if err == nil {
		nets = append(nets, routes...)
	}
	return nets, nil
}

func toPrefix(ip net.IP, mask net.IPMask) (netip.Prefix, bool) {
	addr, ok := netip.AddrFromSlice(ip.To4())
	if !ok {
		return netip.Prefix{}, false
	}
	ones, bits := mask.Size()
	if bits != 32 {
		return netip.Prefix{}, false
	}
	return netip.PrefixFrom(addr, ones).Masked(), true
}

// readRoutes parses the kernel's IPv4 routing table. Destination and Mask are
// little-endian hex; the default route (mask 0) and routes that are down are
// skipped.
func readRoutes(path string) ([]HostNet, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []HostNet
	sc := bufio.NewScanner(f)
	sc.Scan() // header
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 8 {
			continue
		}
		var flags, dst, mask uint32
		if _, err := fmt.Sscanf(fields[3], "%x", &flags); err != nil || flags&1 == 0 { // RTF_UP
			continue
		}
		if _, err := fmt.Sscanf(fields[1], "%x", &dst); err != nil {
			continue
		}
		if _, err := fmt.Sscanf(fields[7], "%x", &mask); err != nil || mask == 0 {
			continue
		}
		var d, m [4]byte
		binary.LittleEndian.PutUint32(d[:], dst)
		binary.LittleEndian.PutUint32(m[:], mask)
		p, ok := toPrefix(net.IP(d[:]), net.IPMask(m[:]))
		if !ok || p.Addr().IsLoopback() {
			continue
		}
		out = append(out, HostNet{What: fmt.Sprintf("route via %s", fields[0]), Prefix: p})
	}
	return out, sc.Err()
}

// HostConflicts checks p against this host.
func HostConflicts(p netip.Prefix) []HostNet {
	nets, err := HostNets()
	if err != nil {
		return nil
	}
	return Conflicts(p, nets)
}

// Describe turns conflicts into a message an operator can act on.
func Describe(p netip.Prefix, conflicts []HostNet) string {
	if len(conflicts) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "the mesh range %s overlaps networks this host uses:", p)
	for _, c := range conflicts {
		fmt.Fprintf(&b, "\n  - %s", c)
	}
	b.WriteString("\ncontainers could not reach those networks; choose a range that overlaps none of them (for example 172.29.0.0/16, 172.28.0.0/16 or 198.19.0.0/16)")
	return b.String()
}
