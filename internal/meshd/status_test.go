package meshd

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseUAPIPeersAllowlistsAndOmitsSecrets(t *testing.T) {
	priv, _ := GenerateKey()
	peerPub := priv.PublicKey()
	psk, _ := GenerateKey()
	uapi := "private_key=" + priv.Hex() + "\nlisten_port=51820\n" +
		"public_key=" + peerPub.Hex() + "\npreshared_key=" + psk.Hex() + "\nprotocol_version=1\n" +
		"endpoint=198.51.100.2:51820\nlast_handshake_time_sec=1792700000\nlast_handshake_time_nsec=5\n" +
		"tx_bytes=1200\nrx_bytes=3400\npersistent_keepalive_interval=25\nallowed_ip=100.64.2.0/24\n" +
		"public_key=" + psk.PublicKey().Hex() + "\nlast_handshake_time_sec=0\nlast_handshake_time_nsec=0\nrx_bytes=0\ntx_bytes=0\n"
	peers := ParseUAPIPeers(uapi)
	if len(peers) != 2 {
		t.Fatalf("peers = %+v", peers)
	}
	p := peers[0]
	if p.PublicKey != peerPub.String() || p.Endpoint != "198.51.100.2:51820" || p.RxBytes != 3400 || p.TxBytes != 1200 ||
		p.LastHandshake == nil || p.LastHandshake.Unix() != 1792700000 || len(p.AllowedIPs) != 1 {
		t.Fatalf("peer = %+v", p)
	}
	if peers[1].LastHandshake != nil {
		t.Fatalf("never-handshaken peer has a handshake: %+v", peers[1])
	}
	path := filepath.Join(t.TempDir(), "status.json")
	if err := WriteRouterStatus(path, RouterStatus{ObservedAt: time.Now(), Peers: peers}); err != nil {
		t.Fatal(err)
	}
	got, err := ReadRouterStatus(path)
	if err != nil || len(got.Peers) != 2 {
		t.Fatalf("round trip: %+v %v", got, err)
	}
	data, _ := json.Marshal(got)
	for _, secret := range []string{priv.Hex(), priv.String(), psk.Hex(), psk.String(), "private_key", "preshared_key"} {
		if strings.Contains(string(data), secret) {
			t.Fatalf("status contains secret %q: %s", secret, data)
		}
	}
}

func TestVerdict(t *testing.T) {
	now := time.Now()
	recent, old := now.Add(-time.Minute), now.Add(-10*time.Minute)
	for _, tc := range []struct {
		name     string
		router   *RouterStatus
		stale    bool
		expected int
		want     string
	}{
		{"no observation", nil, false, 1, TrafficUnknown},
		{"stale observation", &RouterStatus{Peers: []PeerStatus{{LastHandshake: &recent, RxBytes: 1}}}, true, 1, TrafficUnknown},
		{"one node", &RouterStatus{}, false, 0, TrafficSingleNode},
		{"never handshaken", &RouterStatus{Peers: []PeerStatus{{}}}, false, 1, TrafficConfigured},
		{"old handshake is idle, not an outage", &RouterStatus{Peers: []PeerStatus{{LastHandshake: &old, RxBytes: 9}}}, false, 1, TrafficConfigured},
		{"recent handshake with data", &RouterStatus{Peers: []PeerStatus{{}, {LastHandshake: &recent, RxBytes: 9}}}, false, 2, TrafficVerified},
	} {
		if got := Verdict(tc.router, tc.stale, tc.expected, now); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
}
