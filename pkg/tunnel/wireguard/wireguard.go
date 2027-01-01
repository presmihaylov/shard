package wireguard

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun/netstack"

	"github.com/presmihaylov/shard/pkg/dns"
	"github.com/presmihaylov/shard/pkg/tunnel"
)

const (
	// handshakeLife is how long a peer counts as there after its last handshake: WireGuard makes a new one every 2 minutes, and drops the keys after 3.
	handshakeLife = 3 * time.Minute
	checkEvery    = 2 * time.Second
	// connectEvery is the same while the first handshake is waited for, as a connection may wait for it too.
	connectEvery = 100 * time.Millisecond
	// resolveEvery is how often the name of an endpoint that does not answer is looked up again.
	resolveEvery   = 30 * time.Second
	resolveTimeout = 10 * time.Second
)

// Tunnel is one WireGuard interface that lives in this process.
type Tunnel struct {
	cfg    Config
	device *device.Device
	net    *netstack.Net
	// reach refuses an endpoint's address once its name is looked up.
	reach  func(netip.Addr) error
	log    *log.Logger
	cancel context.CancelFunc
	done   chan struct{}

	mu     sync.Mutex
	status tunnel.Status
}

// Open starts the tunnel and returns at once; a peer that does not answer shows in Status.
func Open(cfg Config, reach func(netip.Addr) error, logger *log.Logger) (*Tunnel, error) {
	tun, stack, err := netstack.CreateNetTUN(cfg.addresses, nil, cfg.mtu)
	if err != nil {
		return nil, fmt.Errorf("make the WireGuard stack: %w", err)
	}
	dev := device.NewDevice(tun, conn.NewDefaultBind(), &device.Logger{Verbosef: device.DiscardLogf, Errorf: logger.Printf})
	ctx, cancel := context.WithCancel(context.Background())
	t := &Tunnel{cfg: cfg, device: dev, net: stack, reach: reach, log: logger, cancel: cancel, done: make(chan struct{}), status: tunnel.Status{State: tunnel.Connecting, Reason: "waiting for the WireGuard server to answer", Opening: true}}
	if err := dev.IpcSet(cfg.uapi()); err != nil {
		cancel()
		dev.Close()

		return nil, errors.New("WireGuard refused the config")
	}
	if err := dev.Up(); err != nil {
		cancel()
		dev.Close()

		return nil, fmt.Errorf("start WireGuard: %w", err)
	}
	go t.watch(ctx)

	return t, nil
}

// uapi is the config less the endpoints, which may be names and are set as each one resolves.
func (c Config) uapi() string {
	var b strings.Builder
	fmt.Fprintf(&b, "private_key=%s\n", hex.EncodeToString(c.private.Bytes()))
	for _, p := range c.peers {
		fmt.Fprintf(&b, "public_key=%s\n", p.public)
		if p.preshared != "" {
			fmt.Fprintf(&b, "preshared_key=%s\n", p.preshared)
		}
		for _, prefix := range p.allowed {
			fmt.Fprintf(&b, "allowed_ip=%s\n", prefix)
		}
	}

	return b.String()
}

// watch keeps the status, and looks an endpoint's name up again while its peer is silent.
func (t *Tunnel) watch(ctx context.Context) {
	defer close(t.done)
	resolved := make([]time.Time, len(t.cfg.peers))
	endpoints := make([]netip.AddrPort, len(t.cfg.peers))
	problems := make([]error, len(t.cfg.peers))
	patience := time.Now().Add(tunnel.FirstWait)
	for {
		last, err := t.handshakes()
		var silent []string
		if err != nil {
			silent = append(silent, err.Error())
		}
		for i, p := range t.cfg.peers {
			if err != nil || time.Since(last[p.public]) < handshakeLife {
				continue
			}
			reason := "no answer from " + net.JoinHostPort(p.host, strconv.Itoa(int(p.port)))
			if time.Since(resolved[i]) >= resolveEvery {
				resolved[i] = time.Now()
				problems[i] = t.point(ctx, p, &endpoints[i])
			}
			if problems[i] != nil {
				reason += ": " + problems[i].Error()
			}
			silent = append(silent, reason)
		}
		t.mu.Lock()
		t.status = statusOf(strings.Join(silent, "; "), err == nil && len(silent) < len(t.cfg.peers), time.Now().Before(patience))
		pace := checkEvery
		if t.status.Opening {
			pace = connectEvery
		}
		t.mu.Unlock()

		select {
		case <-ctx.Done():
			return
		case <-time.After(pace):
		}
	}
}

func statusOf(silent string, up, early bool) tunnel.Status {
	if up {
		return tunnel.Status{State: tunnel.Connected, Reason: silent}
	}
	if early {
		return tunnel.Status{State: tunnel.Connecting, Reason: silent, Opening: true}
	}

	// WireGuard drops what it does not trust without a word, so a wrong key looks like a server that is off.
	return tunnel.Status{State: tunnel.Failed, Reason: silent + ". Check the keys, the endpoint and the firewall of the server"}
}

// point sends a peer's packets to where its endpoint is now.
func (t *Tunnel) point(ctx context.Context, p peer, held *netip.AddrPort) error {
	ctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", p.host)
	if err != nil {
		return err
	}
	// IPv4 first, as a host without IPv6 still resolves an IPv6 address.
	slices.SortStableFunc(addrs, func(a, b netip.Addr) int { return a.Unmap().BitLen() - b.Unmap().BitLen() })
	to := netip.AddrPortFrom(addrs[0].Unmap(), p.port)
	if to == *held {
		return nil
	}
	if err := t.reach(to.Addr()); err != nil {
		return err
	}
	if err := t.device.IpcSet(fmt.Sprintf("public_key=%s\nupdate_only=true\nendpoint=%s\npersistent_keepalive_interval=%d\n", p.public, to, p.keepalive)); err != nil {
		return errors.New("WireGuard refused the endpoint")
	}
	*held = to

	return nil
}

// handshakes is when each peer last proved itself, by its public key.
func (t *Tunnel) handshakes() (map[string]time.Time, error) {
	state, err := t.device.IpcGet()
	if err != nil {
		return nil, fmt.Errorf("read the WireGuard state: %w", err)
	}
	last := map[string]time.Time{}
	public := ""
	for line := range strings.SplitSeq(state, "\n") {
		key, value, _ := strings.Cut(line, "=")
		switch key {
		case "public_key":
			public = value
		case "last_handshake_time_sec":
			seconds, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				return nil, errors.New("read the WireGuard state: a handshake has no time")
			}
			last[public] = time.Unix(seconds, 0)
		}
	}

	return last, nil
}

func (t *Tunnel) Dial(ctx context.Context, proto, address string) (net.Conn, error) {
	return t.net.DialContext(ctx, proto, address)
}

func (t *Tunnel) Routes() []netip.Prefix { return t.cfg.Routes() }

func (t *Tunnel) Domains() []string { return t.cfg.Domains() }

func (t *Tunnel) Search() string {
	if domains := t.cfg.Domains(); len(domains) != 0 && domains[0] != tunnel.EveryName {
		return domains[0]
	}

	return ""
}

func (t *Tunnel) Exchange(ctx context.Context, proto, _ string, msg []byte) ([]byte, error) {
	if !t.Status().Up() {
		return nil, errors.New("the VPN is not up")
	}

	return dns.Exchange(ctx, t.Dial, t.cfg.servers, proto, msg)
}

func (t *Tunnel) Status() tunnel.Status {
	t.mu.Lock()
	defer t.mu.Unlock()

	return t.status
}

func (t *Tunnel) Identity() tunnel.Identity {
	return tunnel.Identity{Addresses: slices.Clone(t.cfg.addresses)}
}

func (t *Tunnel) Close() error {
	t.cancel()
	<-t.done
	t.device.Close()

	return nil
}
