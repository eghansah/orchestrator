package nettroubleshoot

import "net"

// CIDRsOverlap reports whether a and b share any address. CIDR-aligned
// blocks never partially overlap — if they intersect at all, one is a subset
// of the other — so checking each network's base address against the other
// is sufficient.
func CIDRsOverlap(a, b *net.IPNet) bool {
	return a.Contains(b.IP) || b.Contains(a.IP)
}

// hostSubnet is one of this node's real network interfaces and its subnet.
type hostSubnet struct {
	Iface string
	Net   *net.IPNet
}

// hostInterfaceSubnets returns each of this node's real (non-loopback, IPv4)
// network interface subnets.
func hostInterfaceSubnets() ([]hostSubnet, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var subnets []hostSubnet
	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if !ok || ipNet.IP.To4() == nil || ipNet.IP.IsLoopback() {
				continue
			}
			subnets = append(subnets, hostSubnet{Iface: iface.Name, Net: ipNet})
		}
	}
	return subnets, nil
}
