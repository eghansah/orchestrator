package wlmtls

import "time"

// ProxyStatus is what a proxy writes about itself.
type ProxyStatus struct {
	Applied      string    `json:"applied"` // security epoch HAProxy runs
	Running      bool      `json:"running"`
	RequiresTLS  bool      `json:"requires_tls"`
	CertSerial   string    `json:"cert_serial"`
	CertNotAfter time.Time `json:"cert_not_after"`
	Error        string    `json:"error,omitempty"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// StatusMaxAge is how old a status may be before the proxy counts as stuck.
const StatusMaxAge = 15 * time.Second
