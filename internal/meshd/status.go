package meshd

import (
	"bufio"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// RouterStatusFile is the status file meshrouterd keeps next to peers.conf.
const RouterStatusFile = "status.json"

// RouterStatusPath returns <dataDir>/mesh/status.json as seen by the host.
func RouterStatusPath(dataDir string) string {
	return filepath.Join(dataDir, "mesh", RouterStatusFile)
}

// RouterStatusMaxAge is how old a router status observation may be before it
// is reported as stale (the router writes it every poll interval).
const RouterStatusMaxAge = 30 * time.Second

// HandshakeFresh bounds what counts as a recent WireGuard handshake. Peers
// re-handshake at least every two minutes while traffic or keepalives flow.
const HandshakeFresh = 3 * time.Minute

// Check is the state of one observable component.
type Check struct {
	OK    bool      `json:"ok"`
	Error string    `json:"error,omitempty"`
	Since time.Time `json:"since,omitzero"` // when OK last changed
}

// Set records a new observation, keeping Since when the outcome is unchanged.
func (c *Check) Set(err error, now time.Time) {
	ok := err == nil
	if ok != c.OK || c.Since.IsZero() {
		c.Since = now
	}
	c.OK = ok
	c.Error = ""
	if err != nil {
		c.Error = err.Error()
	}
}

// PeerStatus is the allowlisted runtime view of one WireGuard peer. Keys are
// public keys; private and preshared keys are never parsed or recorded.
type PeerStatus struct {
	PublicKey     string     `json:"public_key"` // base64
	Endpoint      string     `json:"endpoint,omitempty"`
	AllowedIPs    []string   `json:"allowed_ips,omitempty"`
	LastHandshake *time.Time `json:"last_handshake,omitempty"` // nil: never
	RxBytes       uint64     `json:"rx_bytes"`
	TxBytes       uint64     `json:"tx_bytes"`
}

// RouterStatus is meshrouterd's runtime status, atomically replaced on every
// poll. It contains no secrets.
type RouterStatus struct {
	ObservedAt time.Time    `json:"observed_at"`
	Device     string       `json:"device"`
	MeshAddr   string       `json:"mesh_addr"`
	ListenPort int          `json:"listen_port"`
	Gateway    Check        `json:"gateway"` // gateway address on the mesh bridge
	DNS        Check        `json:"dns"`     // gateway resolver on port 53
	Peers      []PeerStatus `json:"peers"`
	PeerError  string       `json:"peer_error,omitempty"` // last peers.conf apply/read failure
}

// ParseUAPIPeers extracts the allowlisted peer fields from a wireguard-go
// IpcGet dump. Every other key, including private_key and preshared_key, is
// discarded without being stored.
func ParseUAPIPeers(uapi string) []PeerStatus {
	var peers []PeerStatus
	var cur *PeerStatus
	var hsSec, hsNsec int64
	flush := func() {
		if cur == nil {
			return
		}
		if hsSec != 0 || hsNsec != 0 {
			t := time.Unix(hsSec, hsNsec).UTC()
			cur.LastHandshake = &t
		}
		peers = append(peers, *cur)
		cur, hsSec, hsNsec = nil, 0, 0
	}
	scanner := bufio.NewScanner(strings.NewReader(uapi))
	for scanner.Scan() {
		key, value, ok := strings.Cut(scanner.Text(), "=")
		if !ok {
			continue
		}
		if key == "public_key" {
			flush()
			cur = &PeerStatus{PublicKey: hexToBase64(value)}
			continue
		}
		if cur == nil {
			continue // interface-level keys, including private_key
		}
		switch key {
		case "endpoint":
			cur.Endpoint = value
		case "allowed_ip":
			cur.AllowedIPs = append(cur.AllowedIPs, value)
		case "last_handshake_time_sec":
			hsSec, _ = strconv.ParseInt(value, 10, 64)
		case "last_handshake_time_nsec":
			hsNsec, _ = strconv.ParseInt(value, 10, 64)
		case "rx_bytes":
			cur.RxBytes, _ = strconv.ParseUint(value, 10, 64)
		case "tx_bytes":
			cur.TxBytes, _ = strconv.ParseUint(value, 10, 64)
		}
	}
	flush()
	return peers
}

func hexToBase64(h string) string {
	raw, err := hex.DecodeString(h)
	if err != nil || len(raw) != keyLen {
		return "invalid"
	}
	return base64.StdEncoding.EncodeToString(raw)
}

// WriteRouterStatus atomically replaces the status file.
func WriteRouterStatus(path string, s RouterStatus) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(path, data, 0o600)
}

// ReadRouterStatus reads the status file written by meshrouterd.
func ReadRouterStatus(path string) (RouterStatus, error) {
	var s RouterStatus
	data, err := os.ReadFile(path)
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(data, &s); err != nil {
		return s, fmt.Errorf("parse %s: %w", path, err)
	}
	return s, nil
}

// Traffic verdicts. No recent handshake means unverified or idle, not an
// outage: WireGuard is silent until traffic or a keepalive flows.
const (
	TrafficUnknown    = "unknown"     // no fresh router observation
	TrafficSingleNode = "single-node" // no remote peers expected; valid
	TrafficConfigured = "configured"  // peers configured, none handshaken recently
	TrafficVerified   = "verified"    // at least one recent handshake with data received
)

// Status is this node's mesh diagnostics: configuration on one side,
// observed traffic on the other.
type Status struct {
	Enabled        bool     `json:"enabled"`
	Subnet         string   `json:"subnet,omitempty"`
	Gateway        string   `json:"gateway,omitempty"`
	MeshCIDR       string   `json:"mesh_cidr,omitempty"`
	Network        Check    `json:"network"` // mesh0 matches its spec and attachment is enabled
	NetworkDrift   []string `json:"network_drift,omitempty"`
	PendingCompose []string `json:"pending_compose,omitempty"` // migration not complete while non-empty
	// NeedsRecreation lists running managed containers created before they
	// could be discovered: compose services without the workload identity
	// label, or containers without a mesh address. Redeploy them to fix.
	NeedsRecreation []string      `json:"needs_recreation,omitempty"`
	LastReconcile   time.Time     `json:"last_reconcile,omitzero"` // last successful network check
	LastError       string        `json:"last_error,omitempty"`
	ExpectedPeers   int           `json:"expected_peers"`   // other registered nodes
	ConfiguredPeers int           `json:"configured_peers"` // with complete mesh facts, rendered into the device config
	PeerConfig      Check         `json:"peer_config"`
	UDPForward      Check         `json:"udp_forward"` // RootlessKit UDP port mapping for the WireGuard port
	Router          *RouterStatus `json:"router,omitempty"`
	RouterStale     bool          `json:"router_stale,omitempty"`
	Traffic         string        `json:"traffic"`
}

// Verdict classifies traffic from the router observation alone.
func Verdict(router *RouterStatus, stale bool, expectedPeers int, now time.Time) string {
	if router == nil || stale {
		return TrafficUnknown
	}
	for _, p := range router.Peers {
		if p.LastHandshake != nil && now.Sub(*p.LastHandshake) <= HandshakeFresh && p.RxBytes > 0 {
			return TrafficVerified
		}
	}
	if expectedPeers == 0 && len(router.Peers) == 0 {
		return TrafficSingleNode
	}
	return TrafficConfigured
}
