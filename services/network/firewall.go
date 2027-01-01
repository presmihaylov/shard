package network

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strconv"

	"github.com/presmihaylov/shard/pkg/dns"
	"github.com/presmihaylov/shard/pkg/hostfw"
	"github.com/presmihaylov/shard/pkg/proxy"
	"github.com/presmihaylov/shard/pkg/sshproxy"
)

// HostFirewall lets the bridge through a firewall the host runs of its own, such as ufw or firewalld.
type HostFirewall interface {
	EnsureRules(ctx context.Context, hole hostfw.Hole) error
	EnsureZone(ctx context.Context, hole hostfw.Hole) error
}

// The zone and policy shard makes in the host's firewall, and the marker that tells its rules, zone and policy from the host's own.
const (
	FirewallName   = "shard"
	FirewallPolicy = "shard-forwarding"
	FirewallMarker = "managed-by-shard"
)

// OpenFirewall lets the resolver, the proxy, the VPN forwarder and routed traffic past the host's firewall, as Docker does for its bridge.
func (s *Service) OpenFirewall(ctx context.Context) error {
	if s.cfg.Firewall == nil {
		return nil
	}

	s.firewall.Lock()
	defer s.firewall.Unlock()

	hole := s.hole()
	// The firewalld zone is permanent, so once is enough; a ufw reload flushes the rules, so every call checks them.
	if !s.zoned {
		if err := s.cfg.Firewall.EnsureZone(ctx, hole); err != nil {
			return fmt.Errorf("open the host firewall for %s: %w", s.cfg.Bridge, err)
		}
		s.zoned = true
	}
	if err := s.cfg.Firewall.EnsureRules(ctx, hole); err != nil {
		return fmt.Errorf("open the host firewall for %s: %w", s.cfg.Bridge, err)
	}

	return nil
}

// hole accepts only what shard's own chains then judge, so it opens no host port they would not.
func (s *Service) hole() hostfw.Hole {
	bridge := s.cfg.Bridge
	gateway := netip.PrefixFrom(s.gateway, s.gateway.BitLen()).String()
	port := strconv.Itoa(dns.Port)

	hole := hostfw.Hole{
		Name:      FirewallName,
		Marker:    FirewallMarker,
		Interface: bridge,
		Policy:    FirewallPolicy,
		Rules: []hostfw.Rule{
			{Chain: "INPUT", Match: []string{"-d", gateway, "-i", bridge, "-p", "udp", "-m", "udp", "--dport", port}},
			{Chain: "INPUT", Match: []string{"-d", gateway, "-i", bridge, "-p", "tcp", "-m", "tcp", "--dport", port}},
			{Chain: "INPUT", Match: []string{"-d", gateway, "-i", bridge, "-p", "tcp", "-m", "multiport", "--dports", fmt.Sprintf("%d,%d,%d", proxy.PlainPort, proxy.TLSPort, sshproxy.Port)}},
			{Chain: "FORWARD", Match: []string{"-i", bridge}},
			{Chain: "FORWARD", Match: []string{"-o", bridge, "-m", "conntrack", "--ctstate", "RELATED,ESTABLISHED"}},
		},
	}
	if vpnPort := s.vpnPort.Load(); vpnPort != 0 {
		hole.Rules = append(hole.Rules, hostfw.Rule{Chain: "INPUT", Match: []string{"-d", gateway, "-i", bridge, "-p", "tcp", "-m", "tcp", "--dport", strconv.Itoa(int(vpnPort))}})
	}

	return hole
}

// tableFamilies are the families of shard's two tables, which every load replaces in one transaction.
var tableFamilies = []string{tableFamily, bridgeFamily}

// KeepTables loads the ruleset again when one of shard's tables is gone or is not what shard loaded, as
// after nft flush ruleset or a restart of the host's nftables service. A load that fails holds the bridge
// down, so no sandbox packet crosses it unjudged, and the next call tries again. It answers what it found.
func (s *Service) KeepTables(ctx context.Context) ([]string, error) {
	s.ensure.Lock()
	defer s.ensure.Unlock()

	// Before the first load there is nothing to compare, unless that load failed and holds the bridge down.
	if s.listed == nil && !s.held {
		return nil, nil
	}

	// A listing that failed says nothing about the tables, so it changes nothing.
	live, err := s.listTables(ctx)
	if err != nil {
		return nil, err
	}
	lost := s.lost(live)
	if len(lost) == 0 {
		return nil, nil
	}

	err = s.load(ctx, nil)
	if _, held := errors.AsType[*HeldChains](err); held {
		return lost, heldReported(err, s.cfg.Report)
	}
	// A cut that failed comes after the tables loaded and read back, so they judge the bridge already.
	if _, uncut := errors.AsType[*UncutError](err); err == nil || uncut {
		return lost, err
	}

	return lost, s.hold(ctx, err)
}

// hold takes the bridge down after a load failed with shard's tables not in the kernel, so no packet
// crosses it unjudged. The next load that succeeds brings it up.
func (s *Service) hold(ctx context.Context, err error) error {
	if downErr := s.rules.SetDown(ctx, s.cfg.Bridge); downErr != nil {
		return fmt.Errorf("load the nft tables: %w; hold the bridge %s down: %w", err, s.cfg.Bridge, downErr)
	}
	s.held = true

	return fmt.Errorf("load the nft tables: %w; the bridge %s carries nothing until they load", err, s.cfg.Bridge)
}

// lost names each table that is gone or is not what the last load read back, and a bridge this held down.
func (s *Service) lost(live map[string]string) []string {
	var lost []string
	for _, family := range tableFamilies {
		listed, found := live[family]
		if !found {
			lost = append(lost, fmt.Sprintf("the nft table %s %s was gone", family, tableName))

			continue
		}
		if s.listed != nil && listed != s.listed[family] {
			lost = append(lost, fmt.Sprintf("the nft table %s %s was not what shard loaded", family, tableName))
		}
	}
	if s.held {
		lost = append(lost, fmt.Sprintf("the bridge %s was held down", s.cfg.Bridge))
	}

	return lost
}

// listTables reads back each of shard's tables by family; a table that is gone has no entry.
func (s *Service) listTables(ctx context.Context) (map[string]string, error) {
	listed := make(map[string]string, len(tableFamilies))
	for _, family := range tableFamilies {
		text, found, err := s.rules.ListTable(ctx, family, tableName)
		if err != nil {
			return nil, fmt.Errorf("list the nft table %s %s: %w", family, tableName, err)
		}
		if found {
			listed[family] = text
		}
	}

	return listed, nil
}

// missing names each of shard's tables a listing lacks.
func missing(listed map[string]string) []string {
	var gone []string
	for _, family := range tableFamilies {
		if _, found := listed[family]; !found {
			gone = append(gone, "table "+family+" "+tableName)
		}
	}

	return gone
}
