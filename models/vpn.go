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
}
