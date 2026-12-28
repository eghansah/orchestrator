package meshd

import (
	"fmt"
	"net"
	"net/netip"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun/netstack"
)

func freeUDPPort(t *testing.T) int {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).Port
}

// oneWayNAT forwards to target from a port of its own and drops whatever comes
// back to it, as a translated outgoing flow does with replies it did not expect.
func oneWayNAT(t *testing.T, target int) int {
	t.Helper()
	in, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	out, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { in.Close(); out.Close() })
	go func() {
		buf := make([]byte, 2048)
		for {
			n, _, err := in.ReadFromUDP(buf)
			if err != nil {
				return
			}
			_, _ = out.WriteToUDP(buf[:n], &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: target})
		}
	}()
	return in.LocalAddr().(*net.UDPAddr).Port
}

// reachable says whether A reaches B when what each sends arrives translated,
// as between two nodes that are both behind RootlessKit.
func reachable(t *testing.T, roaming bool, wait time.Duration) bool {
	t.Helper()
	addrA, addrB := netip.MustParseAddr("10.9.0.1"), netip.MustParseAddr("10.9.0.2")
	portA, portB := freeUDPPort(t), freeUDPPort(t)
	keyA, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	keyB, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	pubA, pubB := keyA.PublicKey(), keyB.PublicKey()

	start := func(addr netip.Addr, priv Key, port int, peer Key, peerAddr netip.Addr, endpoint int) *netstack.Net {
		tunDev, tnet, err := netstack.CreateNetTUN([]netip.Addr{addr}, nil, DefaultMTU)
		if err != nil {
			t.Fatal(err)
		}
		dev := device.NewDevice(tunDev, conn.NewDefaultBind(), device.NewLogger(device.LogLevelSilent, ""))
		t.Cleanup(dev.Close)
		SetRoaming(dev, roaming)
		if err := dev.IpcSet(RenderUAPI(priv, port, []Peer{{PublicKey: peer,
			Endpoint: fmt.Sprintf("127.0.0.1:%d", endpoint), AllowedIPs: peerAddr.String() + "/32"}})); err != nil {
			t.Fatal(err)
		}
		if err := dev.Up(); err != nil {
			t.Fatal(err)
		}
		return tnet
	}
	a := start(addrA, keyA, portA, pubB, addrB, oneWayNAT(t, portB))
	b := start(addrB, keyB, portB, pubA, addrA, oneWayNAT(t, portA))

	l, err := b.ListenTCPAddrPort(netip.AddrPortFrom(addrB, 80))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()

	done := make(chan error, 1)
	go func() {
		c, err := a.DialTCPAddrPort(netip.AddrPortFrom(addrB, 80))
		if err == nil {
			c.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		return err == nil
	case <-time.After(wait):
		return false
	}
}

func TestConfiguredEndpointSurvivesATranslatedSource(t *testing.T) {
	// The first handshake is lost if the other side is not up yet, and
	// WireGuard tries again only after 5 s, so both waits outlast that.
	if !reachable(t, false, 30*time.Second) {
		t.Error("keeping the configured endpoint: B was not reached")
	}
	// The control: this is the failure the setting exists to prevent.
	if reachable(t, true, 8*time.Second) {
		t.Error("with roaming the translated sources should have captured the replies")
	}
}
