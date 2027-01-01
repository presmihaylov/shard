package tunnel

import (
	"fmt"
	"time"
)

// What one VPN, and all of them, may take of a host they share with every other sandbox.
const (
	// MaxVPNs is how many VPNs one host holds.
	MaxVPNs = 200
	// MaxRoutes bounds what one VPN carries, as every change of any sandbox's rules goes through all of it.
	MaxRoutes = 1000
	// MaxPeers is for WireGuard alone: each one has queues and timers of its own in this process.
	MaxPeers = 16
	// MaxDomains bounds the names one VPN answers for, as every lookup of its sandboxes goes through them.
	MaxDomains = 100
	// MaxServers is how many nameservers one name has, as many as a resolver reads.
	MaxServers = 3
	// LookupTimeout is the whole of one lookup behind a VPN, under the 5 seconds a guest waits for one.
	LookupTimeout = 4 * time.Second
	// MaxLookups and MaxSourceLookups are of all VPNs and of one sandbox at once, under the DNS server's own 256 and 16, so the internet's names always have room.
	MaxLookups       = 128
	MaxSourceLookups = 12
	// MaxVPNLookups is of one VPN at once, so a nameserver that never answers leaves the other VPNs most of MaxLookups.
	MaxVPNLookups = 32
	// MaxOwnerLookups is of all the VPNs of one owner at once, so four dead VPNs of one customer do not fill MaxLookups.
	MaxOwnerLookups = MaxVPNLookups
)

// LimitError is a VPN that is larger than one may be.
type LimitError struct{ Reason string }

func (e *LimitError) Error() string { return e.Reason }

// TooMany is the error for one thing a VPN has more of than it may.
func TooMany(what string, most int) *LimitError {
	return &LimitError{Reason: fmt.Sprintf("the VPN has more than %d %s, the most one may have", most, what)}
}
