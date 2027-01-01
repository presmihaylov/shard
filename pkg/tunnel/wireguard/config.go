// Package wireguard is a tunnel over wireguard-go and its userspace stack, set up by the file wg-quick takes.
package wireguard

import (
	"bufio"
	"crypto/ecdh"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/presmihaylov/shard/pkg/tunnel"
)

const (
	defaultMTU = 1420
	// defaultKeepalive keeps a tunnel no one uses open through NAT, and its status true.
	defaultKeepalive = 25
)

// Config is a wg-quick file, read.
type Config struct {
	private   *ecdh.PrivateKey
	addresses []netip.Addr
	servers   []netip.AddrPort
	domains   []string
	mtu       int
	peers     []peer
	// routes counts the ranges of all peers.
	routes int
}

type peer struct {
	public, preshared string
	// host and port are the endpoint, whose host may be a name.
	host      string
	port      uint16
	allowed   []netip.Prefix
	keepalive int
}

// Hosts are where the peers' endpoints are, each an address or a name.
func (c Config) Hosts() []string {
	hosts := make([]string, 0, len(c.peers))
	for _, p := range c.peers {
		hosts = append(hosts, p.host)
	}

	return hosts
}

// Routes are the IPv4 ranges the peers carry. A sandbox has IPv4 only, so the IPv6 ones are left out.
func (c Config) Routes() []netip.Prefix {
	var routes []netip.Prefix
	for _, p := range c.peers {
		routes = append(routes, p.allowed...)
	}

	return routes
}

// PublicKey is what the other side knows this tunnel by.
func (c Config) PublicKey() string {
	return base64.StdEncoding.EncodeToString(c.private.PublicKey().Bytes())
}

// Domains are the search domains of the DNS line, or every name when it lists servers alone, as wg-quick has it.
func (c Config) Domains() []string {
	if len(c.servers) != 0 && len(c.domains) == 0 {
		return []string{"."}
	}

	return slices.Clone(c.domains)
}

// Parse reads the file wg-quick takes. Its errors name a line by number and never quote it, since any line may hold a key.
func Parse(text string) (Config, error) {
	c := Config{mtu: defaultMTU}
	var section string
	lines := bufio.NewScanner(strings.NewReader(text))
	for n := 1; lines.Scan(); n++ {
		line, _, _ := strings.Cut(lines.Text(), "#")
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") {
			section = strings.ToLower(line)
			if section != "[interface]" && section != "[peer]" {
				return Config{}, fmt.Errorf("line %d: a section is [Interface] or [Peer]", n)
			}
			if section == "[peer]" && len(c.peers) == tunnel.MaxPeers {
				return Config{}, tunnel.TooMany("peers", tunnel.MaxPeers)
			}
			if section == "[peer]" {
				c.peers = append(c.peers, peer{keepalive: defaultKeepalive})
			}

			continue
		}
		key, value, found := strings.Cut(line, "=")
		if !found || section == "" {
			return Config{}, fmt.Errorf("line %d: this is not a WireGuard config: give the whole file, from its [Interface] line", n)
		}
		if err := c.set(section, strings.ToLower(strings.TrimSpace(key)), strings.TrimSpace(value)); err != nil {
			return Config{}, fmt.Errorf("line %d: %w", n, err)
		}
		if over := c.over(); over != nil {
			return Config{}, over
		}
	}
	if err := lines.Err(); err != nil {
		return Config{}, errors.New("a line of the WireGuard config is too long")
	}

	return c, c.check()
}

// over is asked after every line, so nothing is compared or looked up for a file past a limit.
func (c *Config) over() error {
	if c.routes > tunnel.MaxRoutes {
		return tunnel.TooMany("IPv4 ranges in AllowedIPs", tunnel.MaxRoutes)
	}
	if len(c.domains) > tunnel.MaxDomains {
		return tunnel.TooMany("search domains in DNS", tunnel.MaxDomains)
	}
	if len(c.servers) > tunnel.MaxServers {
		return tunnel.TooMany("nameservers in DNS", tunnel.MaxServers)
	}

	return nil
}

func (c *Config) set(section, key, value string) error {
	if section == "[peer]" {
		p := &c.peers[len(c.peers)-1]
		before := len(p.allowed)
		err := p.set(key, value)
		c.routes += len(p.allowed) - before

		return err
	}
	switch key {
	case "privatekey":
		raw, err := decodeKey(value)
		if err != nil {
			return fmt.Errorf("PrivateKey: %w", err)
		}
		c.private, err = ecdh.X25519().NewPrivateKey(raw)
		if err != nil {
			return errors.New("PrivateKey is not a WireGuard key")
		}
	case "address":
		prefixes, err := parsePrefixes(value)
		if err != nil {
			return fmt.Errorf("the Address: %w", err)
		}
		for _, prefix := range prefixes {
			c.addresses = append(c.addresses, prefix.Addr())
		}
	case "dns":
		return c.setDNS(value)
	case "mtu":
		mtu, err := strconv.Atoi(value)
		if err != nil || mtu < 576 || mtu > 9000 {
			return errors.New("MTU is not a number between 576 and 9000")
		}
		c.mtu = mtu
	case "preup", "postup", "predown", "postdown":
		return errors.New("PreUp, PostUp, PreDown and PostDown are commands, and shard runs none: take them out")
	// These say how wg-quick sets up the host, which this tunnel leaves alone.
	case "listenport", "table", "fwmark", "saveconfig":
	default:
		return errors.New("[Interface] has no such setting")
	}

	return nil
}

func (c *Config) setDNS(value string) error {
	for part := range strings.SplitSeq(value, ",") {
		part = strings.TrimSpace(part)
		addr, err := netip.ParseAddr(part)
		if err == nil && addr.Is4() {
			c.servers = append(c.servers, netip.AddrPortFrom(addr, 53))
		}
		if err == nil {
			continue
		}
		domain := strings.ToLower(strings.Trim(part, "."))
		if domain == "" || strings.ContainsAny(domain, " \t/:*") {
			return errors.New("DNS takes addresses and search domains, separated by commas")
		}
		c.domains = append(c.domains, domain)
	}

	return nil
}

func (p *peer) set(key, value string) error {
	switch key {
	case "publickey", "presharedkey":
		raw, err := decodeKey(value)
		if err != nil {
			return fmt.Errorf("a key of this [Peer]: %w", err)
		}
		if key == "publickey" {
			p.public = hex.EncodeToString(raw)

			return nil
		}
		p.preshared = hex.EncodeToString(raw)
	case "allowedips":
		prefixes, err := parsePrefixes(value)
		if err != nil {
			return fmt.Errorf("AllowedIPs: %w", err)
		}
		for _, prefix := range prefixes {
			p.allowed = append(p.allowed, prefix.Masked())
		}
	case "endpoint":
		host, port, err := net.SplitHostPort(value)
		if err != nil || host == "" {
			return errors.New("the Endpoint is not HOST:PORT")
		}
		number, err := strconv.ParseUint(port, 10, 16)
		if err != nil || number == 0 {
			return errors.New("the port of Endpoint is not between 1 and 65535")
		}
		p.host, p.port = host, uint16(number)
	case "persistentkeepalive":
		if value == "off" || value == "0" {
			return nil
		}
		seconds, err := strconv.ParseUint(value, 10, 16)
		if err != nil {
			return errors.New("PersistentKeepalive is not a number of seconds")
		}
		p.keepalive = int(seconds)
	default:
		return errors.New("[Peer] has no such setting")
	}

	return nil
}

func (c *Config) check() error {
	if c.private == nil {
		return errors.New("the WireGuard config has no PrivateKey")
	}
	if len(c.addresses) == 0 {
		return errors.New("the WireGuard config has no IPv4 Address")
	}
	if len(c.peers) == 0 {
		return errors.New("the WireGuard config has no [Peer]")
	}
	var held []netip.Prefix
	for i, p := range c.peers {
		if p.public == "" {
			return fmt.Errorf("[Peer] %d has no PublicKey", i+1)
		}
		if p.host == "" {
			return fmt.Errorf("[Peer] %d has no Endpoint, so nothing here can reach it", i+1)
		}
		for _, prefix := range p.allowed {
			if slices.Contains(held, prefix) {
				return fmt.Errorf("two peers have %s in AllowedIPs", prefix)
			}
			held = append(held, prefix)
		}
	}
	if len(held) == 0 {
		return errors.New("no [Peer] has an IPv4 range in AllowedIPs")
	}

	return c.checkDNS(held)
}

// checkDNS drops a public nameserver the tunnel does not carry, which answers nothing private, and refuses a private one.
func (c *Config) checkDNS(routes []netip.Prefix) error {
	var servers []netip.AddrPort
	for _, server := range c.servers {
		if slices.ContainsFunc(routes, func(p netip.Prefix) bool { return p.Contains(server.Addr()) }) {
			servers = append(servers, server)

			continue
		}
		if server.Addr().IsPrivate() {
			return fmt.Errorf("the nameserver %s is not in AllowedIPs, so the tunnel does not carry it", server.Addr())
		}
	}
	if len(servers) == 0 {
		c.domains = nil
	}
	c.servers = servers

	return nil
}

func parsePrefixes(value string) ([]netip.Prefix, error) {
	var prefixes []netip.Prefix
	for part := range strings.SplitSeq(value, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if !strings.Contains(part, "/") {
			addr, err := netip.ParseAddr(part)
			if err != nil {
				return nil, errors.New("this is not a list of addresses")
			}
			part = netip.PrefixFrom(addr, addr.BitLen()).String()
		}
		prefix, err := netip.ParsePrefix(part)
		if err != nil {
			return nil, errors.New("this is not a list of addresses")
		}
		if prefix.Addr().Is4() {
			prefixes = append(prefixes, prefix)
		}
	}

	return prefixes, nil
}

func decodeKey(value string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(value)
	if err != nil || len(raw) != 32 {
		return nil, errors.New("this is not a WireGuard key")
	}

	return raw, nil
}
