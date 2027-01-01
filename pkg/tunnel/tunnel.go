// Package tunnel joins a private network from a userspace stack inside the daemon, so the host gets no interface, no route and no address of it.
package tunnel

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"strings"
	"time"
)

// Tunnel is one live connection to a private network, with an identity of its own there.
type Tunnel interface {
	// Dial opens a connection inside the network, and never outside it.
	Dial(ctx context.Context, proto, address string) (net.Conn, error)
	// Routes are the IPv4 ranges the network says it carries.
	Routes() []netip.Prefix
	// Domains are the names the network resolves itself, each with every name under it; "." is every name there is.
	Domains() []string
	// Search is the domain a name of one label is under, and empty when the network says none.
	Search() string
	// Exchange asks the network's own nameserver for name one DNS message.
	Exchange(ctx context.Context, proto, name string, msg []byte) ([]byte, error)
	Status() Status
	Identity() Identity
	Close() error
}

// EveryName is the domain of a network whose nameservers take every question.
const EveryName = "."

// Match is the most exact of the domains name is under, and empty when it is under none.
func Match(name string, domains []string) string {
	best := ""
	for _, domain := range domains {
		under := domain == EveryName || name == domain || strings.HasSuffix(name, "."+domain)
		if under && len(domain) > len(best) {
			best = domain
		}
	}

	return best
}

// State is how a tunnel does.
type State string

const (
	Connected  State = "connected"
	Connecting State = "connecting"
	Failed     State = "failed"
)

// Status is whether the network answers, and why not, as a sentence for a person.
type Status struct {
	State  State
	Reason string
	// Opening is a tunnel that opened less than FirstWait ago and was not up yet, the one kind worth a short wait.
	Opening bool
	// Limit is set on a network that is larger than a VPN may be.
	Limit *LimitError
}

// Up says the tunnel carries connections now.
func (s Status) Up() bool { return s.State == Connected }

const (
	// FirstWait is how long a tunnel that just opened may take before it counts as down.
	FirstWait  = 30 * time.Second
	readyCheck = 100 * time.Millisecond
)

// Ready gives a tunnel that opened a moment ago, as after a grant or a daemon start, up to most to come up, for as long as still holds. Any other answers at once.
func Ready(ctx context.Context, t Tunnel, most time.Duration, still func() bool) Status {
	ctx, cancel := context.WithTimeout(ctx, most)
	defer cancel()
	for {
		status := t.Status()
		if !status.Opening || !still() {
			return status
		}
		select {
		case <-ctx.Done():
			return status
		case <-time.After(readyCheck):
		}
	}
}

// Identity is who the network takes this end for.
type Identity struct {
	// Name and Tags are only for a network that gives its devices some.
	Name      string       `json:"name,omitempty"`
	Tags      []string     `json:"tags,omitempty"`
	Addresses []netip.Addr `json:"addresses,omitempty"`
}

const maxNameChars = 64

var nameShape = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// ValidName refuses a VPN name that is not one plain lowercase word, and echoes nothing, since a mistyped set can hand over the key as the name.
func ValidName(name string) error {
	if name == "" {
		return errors.New("the vpn name is empty")
	}
	if len(name) > maxNameChars {
		return fmt.Errorf("the vpn name is longer than %d characters", maxNameChars)
	}
	if !nameShape.MatchString(name) {
		return errors.New("the vpn name is not lowercase letters, digits and -, starting with a letter or a digit")
	}

	return nil
}
