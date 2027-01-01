package models

import "time"

// VPNType is how a VPN connects.
type VPNType string

const (
	VPNWireGuard VPNType = "wireguard"
	VPNTailscale VPNType = "tailscale"
)

// VPN is one stored connection to a private network, less what it signs in with.
type VPN struct {
	Name      string    `json:"name"`
	Type      VPNType   `json:"type" enum:"wireguard,tailscale"`
	UpdatedAt time.Time `json:"updated_at"`
	Owner     string    `json:"owner,omitempty" doc:"Whose VPN it is, as the caller named it. All VPNs of one owner share one limit of lookups at once."`
}
