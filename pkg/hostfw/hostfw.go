// Package hostfw lets one interface through the host's own firewall as Docker does, through iptables and firewall-cmd only.
package hostfw

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Run runs one command and returns its stdout. A failure's error carries the exit code, as *exec.ExitError does.
type Run func(ctx context.Context, name string, args ...string) ([]byte, error)

// Rule is one accept in a filter chain, after the host's own rules, with Match in the order iptables -S prints it so a quiet pass finds it.
type Rule struct {
	Chain string
	Match []string
}

// Hole is what one interface needs through the host firewall, and the marker that proves which parts of it are ours.
type Hole struct {
	// Name is the firewalld zone.
	Name string
	// Marker is the comment on every rule and the description of the zone and policy: only what carries it is ours to change or remove.
	Marker string
	// Interface is what the zone holds.
	Interface string
	// Policy lets the zone forward out on firewalld 1.x, where a zone's target no longer covers it.
	Policy string
	Rules  []Rule
}

// Restore loads an iptables-restore script into the filter table as one change, so no packet meets a
// state between two of its lines.
type Restore func(ctx context.Context, script string) error

// Manager drives one host's iptables and firewall-cmd. An empty path is a host without that tool, where every call about it does nothing.
type Manager struct {
	run         Run
	iptables    string
	firewallCmd string
	// restore moves the bridge's rules in one transaction; without it they move one command at a time.
	restore Restore
}

// New takes the runner and the two binaries as the caller found them.
func New(run Run, iptables, firewallCmd string) *Manager {
	return &Manager{run: run, iptables: iptables, firewallCmd: firewallCmd}
}

// WithRestore makes every move of the bridge's rules one transaction through restore.
func (m *Manager) WithRestore(restore Restore) *Manager {
	m.restore = restore

	return m
}

// Local is this host's Manager, which runs each tool as the caller and finds it on PATH.
func Local() *Manager {
	m := New(local, found("iptables"), found("firewall-cmd"))
	if restore := found("iptables-restore"); restore != "" && m.iptables != "" {
		m.restore = func(ctx context.Context, script string) error { return localRestore(ctx, restore, script) }
	}

	return m
}

// localRestore adds the script's lines to the rules the table holds, --noflush keeping every other rule.
func localRestore(ctx context.Context, name, script string) error {
	var stderr bytes.Buffer

	cmd := exec.CommandContext(ctx, name, "-w", "--noflush")
	cmd.Stdin = strings.NewReader(script)
	cmd.Stderr = &stderr
	cmd.WaitDelay = waitDelay
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s -w --noflush: %w: %s", filepath.Base(name), err, strings.TrimSpace(stderr.String()))
	}

	return nil
}

func found(name string) string {
	if _, err := exec.LookPath(name); err != nil {
		return ""
	}

	return name
}

// waitDelay bounds how long a cancelled call waits for the output pipes after the kill signal.
const waitDelay = 2 * time.Second

func local(ctx context.Context, name string, args ...string) ([]byte, error) {
	var stderr bytes.Buffer

	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stderr = &stderr
	cmd.WaitDelay = waitDelay

	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("%s %s: %w: %s", filepath.Base(name), strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}

	return out, nil
}

const (
	// exitNoRule is iptables -C on a rule it did not find, and exitNotRunning is firewall-cmd --state with firewalld off.
	exitNoRule     = 1
	exitNotRunning = 252
	accept         = "ACCEPT"
)

func exitCode(err error) (int, bool) {
	var coded interface{ ExitCode() int }
	if !errors.As(err, &coded) {
		return 0, false
	}

	return coded.ExitCode(), true
}

// EnsureRules keeps the hole's rules in each chain after every rule of the host's own, so a drop the host
// wrote still wins, and only on a host whose chains filter. A pass that finds them in place lists and returns.
func (m *Manager) EnsureRules(ctx context.Context, hole Hole) error {
	if m.iptables == "" {
		return nil
	}

	lines, err := m.listRules(ctx)
	if err != nil {
		return err
	}
	if !filters(lines, hole) {
		return nil
	}

	for _, chain := range hole.chains() {
		if err := m.place(ctx, hole, chain, appended(lines, chain)); err != nil {
			return err
		}
	}

	return nil
}

func (r Rule) args(marker string) []string {
	return slices.Concat(r.Match, []string{"-m", "comment", "--comment", marker, "-j", accept})
}

// chains is each chain the hole has a rule in, in the order its rules first name them.
func (h Hole) chains() []string {
	var chains []string
	for _, rule := range h.Rules {
		if !slices.Contains(chains, rule.Chain) {
			chains = append(chains, rule.Chain)
		}
	}

	return chains
}

func (h Hole) rulesIn(chain string) []Rule {
	var rules []Rule
	for _, rule := range h.Rules {
		if rule.Chain == chain {
			rules = append(rules, rule)
		}
	}

	return rules
}

// appended is a chain's rules in order, each as the fields of its -A line.
func appended(lines []string, chain string) [][]string {
	var rules [][]string
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "-A" && fields[1] == chain {
			rules = append(rules, fields)
		}
	}

	return rules
}

// place keeps one chain's share of the hole as the chain's last rules, or as the last before the host's
// catch-all, a rule that drops every packet and so is the chain's policy written as a rule.
func (m *Manager) place(ctx context.Context, hole Hole, chain string, listed [][]string) error {
	rules := hole.rulesIn(chain)
	end := catchAll(listed, hole.Marker)
	var ours []int
	for at, fields := range listed {
		if tagged(fields, hole.Marker) {
			ours = append(ours, at)
		}
	}

	settled, err := m.settled(ctx, hole, rules, listed, ours, end)
	if err != nil || settled {
		return err
	}
	if m.restore != nil {
		return m.moveAtOnce(ctx, hole, chain, rules, listed, ours, end)
	}

	// Without iptables-restore the move is command by command, and no step drops an accept a packet still
	// reaches before its replacement is in: a copy behind the catch-all carries nothing, so it goes first,
	// the new copies go in ahead of the catch-all, and the old live copies go last. -D drops the first copy
	// that matches, so a shadowed copy whose twin is still live cannot be dropped alone: then nothing changes.
	var live, dead []int
	for _, at := range ours {
		if at < end {
			live = append(live, at)
		} else {
			dead = append(dead, at)
		}
	}
	for _, at := range dead {
		if slices.ContainsFunc(live, func(other int) bool { return slices.Equal(listed[other], listed[at]) }) {
			return fmt.Errorf("a rule that drops every packet splits the %s rules in the %s chain, and moving them without a gap needs iptables-restore", hole.Marker, chain)
		}
	}
	if err := m.drop(ctx, hole.Marker, listed, dead); err != nil {
		return err
	}
	if err := m.insert(ctx, hole, rules, end, len(listed)-len(dead)); err != nil {
		return err
	}

	return m.drop(ctx, hole.Marker, listed, live)
}

// settled is whether the chain holds exactly the hole's rules, as the last ones before its end, the host's own all ahead of them.
// moveAtOnce drops every copy of the bridge's rules and puts them in just ahead of end, in one
// transaction: an accept a packet still reaches stays until its replacement is in. -D drops the first
// copy that matches, so one line per copy drops them all, before the inserts add theirs.
func (m *Manager) moveAtOnce(ctx context.Context, hole Hole, chain string, rules []Rule, listed [][]string, ours []int, end int) error {
	var b strings.Builder
	b.WriteString("*filter\n")
	ahead := 0
	for _, at := range ours {
		fmt.Fprintf(&b, "-D %s\n", strings.Join(listed[at][1:], " "))
		if at < end {
			ahead++
		}
	}
	for i, rule := range rules {
		args := strings.Join(rule.args(hole.Marker), " ")
		if end == len(listed) {
			fmt.Fprintf(&b, "-A %s %s\n", rule.Chain, args)

			continue
		}
		fmt.Fprintf(&b, "-I %s %d %s\n", rule.Chain, end-ahead+i+1, args)
	}
	b.WriteString("COMMIT\n")
	if err := m.restore(ctx, b.String()); err != nil {
		return fmt.Errorf("let %s through the %s chain: %w", hole.Interface, chain, err)
	}

	return nil
}

func (m *Manager) settled(ctx context.Context, hole Hole, rules []Rule, listed [][]string, ours []int, end int) (bool, error) {
	if len(ours) != len(rules) {
		return false, nil
	}
	for i, at := range ours {
		if at != end-len(ours)+i {
			return false, nil
		}
	}
	for _, rule := range rules {
		if slices.ContainsFunc(listed, func(fields []string) bool {
			return strings.Join(fields, " ") == "-A "+rule.Chain+" "+strings.Join(rule.args(hole.Marker), " ")
		}) {
			continue
		}
		present, err := m.holds(ctx, rule, hole.Marker)
		if err != nil || !present {
			return false, err
		}
	}

	return true, nil
}

// catchAll is where the host's first rule that drops or rejects every packet sits, or the chain's length.
func catchAll(listed [][]string, marker string) int {
	for at, fields := range listed {
		if !tagged(fields, marker) && dropsEverything(fields[2:]) {
			return at
		}
	}

	return len(listed)
}

// dropsEverything is a rule with no match whose target drops, as "-j DROP" or "-j REJECT --reject-with icmp-host-prohibited".
func dropsEverything(rule []string) bool {
	if len(rule) < 2 || rule[0] != "-j" {
		return false
	}
	switch rule[1] {
	case "DROP":
		return len(rule) == 2
	case "REJECT":
		return len(rule) == 2 || len(rule) == 4 && rule[2] == "--reject-with"
	}

	return false
}

// insert puts the rules in from position at of a chain that holds length rules, in order, or appends them at its end.
func (m *Manager) insert(ctx context.Context, hole Hole, rules []Rule, at, length int) error {
	for i, rule := range rules {
		where := []string{"-w", "-A", rule.Chain}
		if at < length {
			where = []string{"-w", "-I", rule.Chain, strconv.Itoa(at + i + 1)}
		}
		if _, err := m.run(ctx, m.iptables, slices.Concat(where, rule.args(hole.Marker))...); err != nil {
			return fmt.Errorf("let %s through the %s chain: %w", hole.Interface, rule.Chain, err)
		}
	}

	return nil
}

// drop deletes each listed copy by the spec iptables printed for it, which only a rule that carries the marker matches.
func (m *Manager) drop(ctx context.Context, marker string, listed [][]string, ours []int) error {
	for _, at := range ours {
		if _, err := m.run(ctx, m.iptables, slices.Concat([]string{"-w", "-D"}, listed[at][1:])...); err != nil {
			return fmt.Errorf("drop the %s rule %q: %w", marker, strings.Join(listed[at], " "), err)
		}
	}

	return nil
}

func (m *Manager) listRules(ctx context.Context) ([]string, error) {
	out, err := m.run(ctx, m.iptables, "-w", "-S")
	if err != nil {
		return nil, fmt.Errorf("list the iptables rules: %w", err)
	}

	return strings.Split(strings.TrimSpace(string(out)), "\n"), nil
}

// filters is whether a chain the hole uses could drop: a policy other than ACCEPT, or a rule that is not the hole's.
func filters(lines []string, hole Hole) bool {
	for _, rule := range hole.Rules {
		for _, line := range lines {
			fields := strings.Fields(line)
			if len(fields) < 3 || fields[1] != rule.Chain {
				continue
			}
			if fields[0] == "-P" && fields[2] != accept {
				return true
			}
			if fields[0] == "-A" && !tagged(fields, hole.Marker) {
				return true
			}
		}
	}

	return false
}

func tagged(fields []string, marker string) bool {
	at := slices.Index(fields, "--comment")

	return at >= 0 && at+1 < len(fields) && fields[at+1] == marker
}

// holds asks iptables itself, for a version that prints a rule in another order than Match.
func (m *Manager) holds(ctx context.Context, rule Rule, marker string) (bool, error) {
	_, err := m.run(ctx, m.iptables, slices.Concat([]string{"-w", "-C", rule.Chain}, rule.args(marker))...)
	if err == nil {
		return true, nil
	}
	if code, ok := exitCode(err); ok && code == exitNoRule {
		return false, nil
	}

	return false, fmt.Errorf("check the %s chain for %s: %w", rule.Chain, marker, err)
}

// EnsureZone puts the interface in a permanent zone that accepts it, so a firewalld reload brings the zone back.
func (m *Manager) EnsureZone(ctx context.Context, hole Hole) error {
	running, err := m.firewalldRunning(ctx)
	if err != nil || !running {
		return err
	}

	changed, err := m.ensureZone(ctx, hole)
	if err != nil {
		return err
	}
	policy, err := m.ensurePolicy(ctx, hole)
	if err != nil {
		return err
	}
	live, err := m.firewall(ctx, "--get-zones")
	if err != nil {
		return err
	}
	if !changed && !policy && slices.Contains(strings.Fields(live), hole.Name) {
		return nil
	}

	return m.reload(ctx)
}

func (m *Manager) ensureZone(ctx context.Context, hole Hole) (bool, error) {
	zones, err := m.firewall(ctx, "--permanent", "--get-zones")
	if err != nil {
		return false, err
	}
	created, err := m.claim(ctx, "zone", hole.Name, strings.Fields(zones), hole.Marker)
	if err != nil {
		return false, err
	}

	info, err := m.firewall(ctx, "--permanent", "--info-zone="+hole.Name)
	if err != nil {
		return false, err
	}
	var steps [][]string
	if field(info, "target") != accept {
		steps = append(steps, []string{"--permanent", "--zone=" + hole.Name, "--set-target=" + accept})
	}
	if !slices.Contains(strings.Fields(field(info, "interfaces")), hole.Interface) {
		steps = append(steps, []string{"--permanent", "--zone=" + hole.Name, "--add-interface=" + hole.Interface})
	}

	return created || len(steps) > 0, m.firewallEach(ctx, steps)
}

// ensurePolicy is a no-op before firewalld 1.0, whose zone target still covers what the zone forwards.
func (m *Manager) ensurePolicy(ctx context.Context, hole Hole) (bool, error) {
	policies, supported, err := m.policies(ctx)
	if err != nil || !supported {
		return false, err
	}
	created, err := m.claim(ctx, "policy", hole.Policy, policies, hole.Marker)
	if err != nil {
		return false, err
	}

	info, err := m.firewall(ctx, "--permanent", "--info-policy="+hole.Policy)
	if err != nil {
		return false, err
	}
	var steps [][]string
	if field(info, "target") != accept {
		steps = append(steps, []string{"--permanent", "--policy=" + hole.Policy, "--set-target=" + accept})
	}
	if !slices.Contains(strings.Fields(field(info, "ingress-zones")), hole.Name) {
		steps = append(steps, []string{"--permanent", "--policy=" + hole.Policy, "--add-ingress-zone=" + hole.Name})
	}
	if !slices.Contains(strings.Fields(field(info, "egress-zones")), "ANY") {
		steps = append(steps, []string{"--permanent", "--policy=" + hole.Policy, "--add-egress-zone=ANY"})
	}

	return created || len(steps) > 0, m.firewallEach(ctx, steps)
}

// claim makes a zone or policy that carries the marker, and refuses one that exists without it as the host's own.
func (m *Manager) claim(ctx context.Context, kind, name string, listed []string, marker string) (bool, error) {
	if !slices.Contains(listed, name) {
		return true, m.firewallEach(ctx, [][]string{
			{"--permanent", "--new-" + kind + "=" + name},
			{"--permanent", "--" + kind + "=" + name, "--set-description=" + marker},
		})
	}

	owned, err := m.marked(ctx, kind, name, marker)
	if err != nil {
		return false, err
	}
	if !owned {
		return false, &ForeignError{Kind: kind, Name: name, Marker: marker}
	}

	return false, nil
}

// ForeignError is a zone or policy the host made itself; its text holds no host address, so a client may read it.
type ForeignError struct {
	Kind   string
	Name   string
	Marker string
}

func (e *ForeignError) Error() string {
	return fmt.Sprintf("firewalld has a %s %s without the description %q, so it is the host's own: rename it, or remove it if nothing uses it", e.Kind, e.Name, e.Marker)
}

func (e *ForeignError) Public() string { return e.Error() }

// ours is whether the zone or policy exists and carries the marker.
func (m *Manager) ours(ctx context.Context, kind, name string, listed []string, marker string) (bool, error) {
	if !slices.Contains(listed, name) {
		return false, nil
	}

	return m.marked(ctx, kind, name, marker)
}

func (m *Manager) marked(ctx context.Context, kind, name, marker string) (bool, error) {
	description, err := m.firewall(ctx, "--permanent", "--"+kind+"="+name, "--get-description")
	if err != nil {
		return false, err
	}

	return strings.TrimSpace(description) == marker, nil
}

// policies lists the permanent policies, and reports none supported before firewalld 1.0.
func (m *Manager) policies(ctx context.Context) ([]string, bool, error) {
	version, err := m.firewall(ctx, "--version")
	if err != nil {
		return nil, false, err
	}
	major, _, _ := strings.Cut(strings.TrimSpace(version), ".")
	n, err := strconv.Atoi(major)
	if err != nil {
		return nil, false, fmt.Errorf("read the firewalld version %q: %w", strings.TrimSpace(version), err)
	}
	if n < 1 {
		return nil, false, nil
	}

	listed, err := m.firewall(ctx, "--permanent", "--get-policies")
	if err != nil {
		return nil, false, err
	}

	return strings.Fields(listed), true, nil
}

// field reads one "  key: value" line of what --info-zone and --info-policy print.
func field(info, key string) string {
	for line := range strings.SplitSeq(info, "\n") {
		if value, ok := strings.CutPrefix(strings.TrimSpace(line), key+":"); ok {
			return strings.TrimSpace(value)
		}
	}

	return ""
}

// Close drops every rule, the policy and the zone that carry the hole's marker, and leaves the host's own. It is idempotent.
func (m *Manager) Close(ctx context.Context, hole Hole) error {
	if err := m.closeRules(ctx, hole); err != nil {
		return err
	}

	running, err := m.firewalldRunning(ctx)
	if err != nil || !running {
		return err
	}

	policies, _, err := m.policies(ctx)
	if err != nil {
		return err
	}
	policy, err := m.ours(ctx, "policy", hole.Policy, policies, hole.Marker)
	if err != nil {
		return err
	}
	zones, err := m.firewall(ctx, "--permanent", "--get-zones")
	if err != nil {
		return err
	}
	zone, err := m.ours(ctx, "zone", hole.Name, strings.Fields(zones), hole.Marker)
	if err != nil {
		return err
	}
	var steps [][]string
	if policy {
		steps = append(steps, []string{"--permanent", "--delete-policy=" + hole.Policy})
	}
	if zone {
		steps = append(steps, []string{"--permanent", "--delete-zone=" + hole.Name})
	}
	if len(steps) == 0 {
		return nil
	}
	if err := m.firewallEach(ctx, steps); err != nil {
		return err
	}

	return m.reload(ctx)
}

func (m *Manager) closeRules(ctx context.Context, hole Hole) error {
	if m.iptables == "" {
		return nil
	}

	lines, err := m.listRules(ctx)
	if err != nil {
		return err
	}
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "-A" || !tagged(fields, hole.Marker) {
			continue
		}
		if _, err := m.run(ctx, m.iptables, slices.Concat([]string{"-w", "-D"}, fields[1:])...); err != nil {
			return fmt.Errorf("drop the %s rule %q: %w", hole.Marker, line, err)
		}
	}

	return nil
}

func (m *Manager) firewalldRunning(ctx context.Context) (bool, error) {
	if m.firewallCmd == "" {
		return false, nil
	}

	_, err := m.run(ctx, m.firewallCmd, "--state")
	if err == nil {
		return true, nil
	}
	if code, ok := exitCode(err); ok && code == exitNotRunning {
		return false, nil
	}

	return false, fmt.Errorf("ask firewalld whether it runs: %w", err)
}

func (m *Manager) reload(ctx context.Context) error {
	_, err := m.firewall(ctx, "--reload")

	return err
}

func (m *Manager) firewallEach(ctx context.Context, steps [][]string) error {
	for _, args := range steps {
		if _, err := m.firewall(ctx, args...); err != nil {
			return err
		}
	}

	return nil
}

func (m *Manager) firewall(ctx context.Context, args ...string) (string, error) {
	out, err := m.run(ctx, m.firewallCmd, args...)
	if err != nil {
		return "", fmt.Errorf("firewalld: %w", err)
	}

	return string(out), nil
}
