// Package vpn keeps the VPNs a sandbox may use, on the host and never in a sandbox, and the live tunnel of each.
package vpn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/store"
	"github.com/presmihaylov/shard/pkg/tunnel"
	"github.com/presmihaylov/shard/pkg/tunnel/tailscale"
	"github.com/presmihaylov/shard/pkg/tunnel/wireguard"
	"github.com/presmihaylov/shard/services/network"
)

// ErrNotFound is what a read of a VPN the store does not hold returns. Match it with errors.Is.
var ErrNotFound = errors.New("vpn not found")

const (
	dirPerm  = 0o700
	filePerm = 0o600
	// joinWait is how long a set waits for a Tailscale device to be let in, so a refused auth key is that call's own error.
	joinWait  = 20 * time.Second
	joinCheck = 200 * time.Millisecond
)

// InvalidError is a request refused for what the caller sent, never for a store that could not be read or written.
type InvalidError struct{ Err error }

func (e *InvalidError) Error() string { return e.Err.Error() }

func (e *InvalidError) Unwrap() error { return e.Err }

// LimitError is a VPN larger than one may be.
type LimitError struct{ Err *tunnel.LimitError }

func (e *LimitError) Error() string { return e.Err.Error() }

func (e *LimitError) Unwrap() error { return e.Err }

func (e *LimitError) Public() string { return e.Error() }

// HostFullError is a new VPN on a host that holds as many as it may.
type HostFullError struct{}

func (*HostFullError) Error() string {
	return fmt.Sprintf("this server holds %d vpns, the most one may: remove one first", tunnel.MaxVPNs)
}

func (e *HostFullError) Public() string { return e.Error() }

// KeyInUseError is a WireGuard private key another VPN has. It names no other VPN, which may be another customer's.
type KeyInUseError struct{}

func (*KeyInUseError) Error() string {
	return "this PrivateKey is in use by another vpn on this server, and two connections with one key cut each other off: make a new key for this one"
}

func (e *KeyInUseError) Public() string { return e.Error() }

// JoinError is a network that did not take the device.
type JoinError struct{ Reason string }

func (e *JoinError) Error() string { return "the device did not join the tailnet: " + e.Reason }

func (e *JoinError) Public() string { return e.Error() }

// UnreadableError is one VPN whose file List could not read, so the rest still come back.
type UnreadableError struct {
	Name string
	Err  error
}

func (e *UnreadableError) Error() string { return e.Err.Error() }

func (e *UnreadableError) Unwrap() error { return e.Err }

func (e *UnreadableError) Public() string {
	return fmt.Sprintf("vpn %s cannot be read; ask the server administrator to check the daemon log", e.Name)
}

// Secret is what a VPN signs in with: a WireGuard config whole, or a Tailscale auth key.
type Secret struct {
	Config   string `json:"config,omitempty"`
	AuthKey  string `json:"auth_key,omitempty"`
	Hostname string `json:"hostname,omitempty"`
}

// record is the file on disk. It is the only place the secret is written.
type record struct {
	Type models.VPNType `json:"type"`
	Secret
	// Device names the directory of a Tailscale device's identity, a new one for each set.
	Device string `json:"device,omitempty"`
	// Owner groups the VPNs of one customer. A record from before there were owners has none.
	Owner     string    `json:"owner,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Service is the VPN repository, one file each at mode 0600, and the tunnels that run from it.
type Service struct {
	dir    string
	subnet netip.Prefix
	// reserved says an address is one the host keeps from every VPN, such as its own.
	reserved func(netip.Addr) (bool, error)
	log      *log.Logger

	// naming holds one lock a name, for the whole of a set or a remove: a join takes seconds and must hold up no other VPN.
	naming sync.Map
	// write serializes every change of a file, and a grant that reads one. It is taken after naming, and never while a network is waited for.
	write sync.Mutex

	mu      sync.Mutex
	live    map[string]tunnel.Tunnel
	owners  map[string]string
	broken  map[string]error
	changed func()
	// coming counts the new VPNs that are not stored yet.
	coming int
}

// New prepares the store directory, which is <root>/vpns on the box. The sandboxes' own subnet is never behind a VPN, and no VPN's server is there or at a reserved address.
func New(dir string, subnet netip.Prefix, reserved func(netip.Addr) (bool, error), logger *log.Logger) (*Service, error) {
	if !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("the vpn store needs an absolute path, got %q", dir)
	}
	if err := os.MkdirAll(dir, dirPerm); err != nil {
		return nil, fmt.Errorf("create %s: %w", dir, err)
	}
	// MkdirAll leaves an existing directory's mode alone, and the mode is the whole protection.
	if err := os.Chmod(dir, dirPerm); err != nil {
		return nil, fmt.Errorf("chmod %s: %w", dir, err)
	}

	return &Service{dir: dir, subnet: subnet, reserved: reserved, log: logger, live: map[string]tunnel.Tunnel{}, owners: map[string]string{}, broken: map[string]error{}}, nil
}

// Start opens the tunnel of every stored VPN; one that does not open is reported by its status and holds up no other.
func (s *Service) Start() error {
	s.write.Lock()
	defer s.write.Unlock()
	names, err := s.names()
	if err != nil {
		return err
	}
	var opening sync.WaitGroup
	for _, name := range names {
		opening.Go(func() { s.start(name) })
	}
	opening.Wait()

	return nil
}

func (s *Service) start(name string) {
	rec, err := s.read(name)
	if err == nil {
		var t tunnel.Tunnel
		if t, err = s.open(name, rec); err == nil {
			s.put(name, rec.Owner, t)

			return
		}
	}
	s.log.Printf("vpn %s: %v", name, err)
	s.mu.Lock()
	s.broken[name] = err
	s.mu.Unlock()
}

// Watch takes what runs when the routes or the names behind a VPN change.
func (s *Service) Watch(changed func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.changed = changed
}

func (s *Service) notify() {
	s.mu.Lock()
	changed := s.changed
	s.mu.Unlock()
	if changed != nil {
		changed()
	}
}

// Close ends every tunnel; the daemon's own end is the only caller.
func (s *Service) Close() error {
	s.write.Lock()
	defer s.write.Unlock()
	s.mu.Lock()
	live := s.live
	s.live = map[string]tunnel.Tunnel{}
	s.mu.Unlock()
	var errs error
	for name, t := range live {
		if err := t.Close(); err != nil {
			errs = errors.Join(errs, fmt.Errorf("close vpn %s: %w", name, err))
		}
	}

	return errs
}

func (s *Service) put(name, owner string, t tunnel.Tunnel) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.live[name] = t
	s.owners[name] = owner
	delete(s.broken, name)
}

// Tunnel is the live tunnel of a VPN, or nil when it has none.
func (s *Service) Tunnel(name string) tunnel.Tunnel {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.live[name]
}

// Owner is whose VPN it is, or empty when nobody said. Every lookup asks, so it reads no file.
func (s *Service) Owner(name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.owners[name]
}

// SetOwner changes whose VPN it is and nothing else: the tunnel stays up, and the time of its last set stays.
func (s *Service) SetOwner(name, owner string) (models.VPN, error) {
	if err := ValidName(name); err != nil {
		return models.VPN{}, &InvalidError{Err: err}
	}
	if owner != "" && !ownerShape.MatchString(owner) {
		return models.VPN{}, &InvalidError{Err: errors.New("the owner is not letters, digits, '.', '_' and '-', at most 64 of them, starting with a letter or a digit")}
	}
	// A set that is under way stores the owner it read at its start.
	defer s.hold(name)()
	s.write.Lock()
	defer s.write.Unlock()
	rec, err := s.read(name)
	if err != nil {
		return models.VPN{}, err
	}
	if rec.Owner != owner {
		rec.Owner = owner
		if err := s.save(name, rec); err != nil {
			return models.VPN{}, err
		}
	}
	s.mu.Lock()
	s.owners[name] = owner
	s.mu.Unlock()

	return rec.public(name), nil
}

// Routes are the private ranges behind a VPN, less what no tunnel may take. One without a tunnel, as it did not open or
// was removed while a sandbox holds it, may lead anywhere private, so it keeps all of it from leaving another way.
func (s *Service) Routes(name string) []netip.Prefix {
	routes := slices.Clone(network.Private)
	if t := s.Tunnel(name); t != nil {
		routes = t.Routes()
	}

	return slices.DeleteFunc(private(routes), func(p netip.Prefix) bool { return s.carries(p) != nil })
}

// private is the private part of the ranges: a range that holds private ones, such as 0.0.0.0/0, stands for those alone.
func private(routes []netip.Prefix) []netip.Prefix {
	var parts []netip.Prefix
	for _, route := range routes {
		if network.NamesPrivate(route) {
			parts = append(parts, route)

			continue
		}
		for _, p := range network.Private {
			if route.Overlaps(p) && !network.Closed(p).IsValid() {
				parts = append(parts, p)
			}
		}
	}

	return network.Fold(parts)
}

// carries says why a range may not go through a VPN.
func (s *Service) carries(p netip.Prefix) error {
	if never := network.Closed(p); never.IsValid() {
		return fmt.Errorf("%s overlaps %s, which no sandbox reaches", p, never)
	}
	if s.subnet.Bits() <= p.Bits() && s.subnet.Contains(p.Addr()) {
		return fmt.Errorf("%s is inside %s, which the sandboxes themselves use", p, s.subnet)
	}

	return nil
}

// reach refuses a VPN server at an address the daemon may send a customer's packets to on no account: it sends them from the host itself.
func (s *Service) reach(addr netip.Addr) error {
	addr = addr.Unmap()
	own, err := s.reserved(addr)
	if err != nil {
		return err
	}
	if own || s.subnet.Contains(addr) {
		return errors.New("it leads to this server itself, its sandboxes or its cloud's metadata")
	}

	return nil
}

// Domains are the names a VPN's own nameserver answers. Without a tunnel they are the last ones known, so that none of them is asked anywhere else.
func (s *Service) Domains(name string) []string {
	if t := s.Tunnel(name); t != nil {
		return t.Domains()
	}
	blob, err := os.ReadFile(s.domainsPath(name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	var domains []string
	if err == nil {
		err = json.Unmarshal(blob, &domains)
	}
	if err != nil {
		s.log.Printf("vpn %s: read its last names: %v", name, err)
	}

	return domains
}

// changedBehind keeps the names now behind a VPN before the sandboxes that hold it are told.
func (s *Service) changedBehind(name string) {
	if t := s.Tunnel(name); t != nil {
		if err := s.keepDomains(name, t.Domains()); err != nil {
			s.log.Printf("vpn %s: %v", name, err)
		}
	}
	s.notify()
}

func (s *Service) keepDomains(name string, domains []string) error {
	blob, err := json.Marshal(domains)
	if err != nil {
		return fmt.Errorf("encode the names behind vpn %s: %w", name, err)
	}
	if err := store.WriteFile(s.domainsPath(name), blob, filePerm); err != nil {
		return fmt.Errorf("keep the names behind vpn %s: %w", name, err)
	}

	return nil
}

// Status is how the tunnel does now.
func (s *Service) Status(name string) tunnel.Status {
	if t := s.Tunnel(name); t != nil {
		return t.Status()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.broken[name]; err != nil {
		return tunnel.Status{State: tunnel.Failed, Reason: err.Error()}
	}

	return tunnel.Status{State: tunnel.Connecting, Reason: "the server is starting it"}
}

// Identity is who the network takes the VPN for.
func (s *Service) Identity(name string) tunnel.Identity {
	if t := s.Tunnel(name); t != nil {
		return t.Identity()
	}

	return tunnel.Identity{}
}

// Freeze runs fn while no write can land, so a check of a VPN's routes and the grant it allows see one store.
func (s *Service) Freeze(fn func() error) error {
	s.write.Lock()
	defer s.write.Unlock()

	return fn()
}

// Set stores a VPN and brings its tunnel up, or replaces the one of that name and keeps its owner; check runs with what is behind the new one before anything changes.
func (s *Service) Set(ctx context.Context, name string, kind models.VPNType, secret Secret, check func(routes []netip.Prefix, domains []string) error) (models.VPN, error) {
	if err := ValidName(name); err != nil {
		return models.VPN{}, &InvalidError{Err: err}
	}
	defer s.hold(name)()
	old, err := s.read(name)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return models.VPN{}, err
	}
	if old.Type == "" {
		release, err := s.room()
		if err != nil {
			return models.VPN{}, err
		}
		defer release()
	}
	rec := record{Type: kind, Secret: secret, Owner: old.Owner, UpdatedAt: time.Now().UTC()}
	if kind == models.VPNTailscale {
		rec.Device = fmt.Sprintf("%s.%d", name, rec.UpdatedAt.UnixNano())
	}
	if err := s.valid(name, rec); err != nil {
		return models.VPN{}, err
	}

	t, err := s.open(name, rec)
	if err != nil {
		return models.VPN{}, errors.Join(err, s.forget(rec))
	}
	if kind == models.VPNTailscale {
		if err := joined(ctx, t); err != nil {
			return models.VPN{}, errors.Join(err, s.leave(t), s.forget(rec))
		}
		// The device has an identity of its own now, so what let it in is not kept.
		rec.AuthKey = ""
	}
	before, err := s.commit(name, rec, t, check)
	if err != nil {
		return models.VPN{}, errors.Join(err, s.leave(t), s.forget(rec))
	}
	if before != nil {
		err = errors.Join(s.leave(before), s.forget(old))
	}

	return rec.public(name), err
}

// commit puts an open tunnel in the place of the one before, which it answers.
func (s *Service) commit(name string, rec record, t tunnel.Tunnel, check func(routes []netip.Prefix, domains []string) error) (tunnel.Tunnel, error) {
	s.write.Lock()
	defer s.write.Unlock()
	if rec.Type == models.VPNWireGuard {
		// Another set may have stored the key since the first look.
		if err := s.valid(name, rec); err != nil {
			return nil, err
		}
	}
	if err := check(private(t.Routes()), t.Domains()); err != nil {
		return nil, err
	}
	// First, so a VPN is never stored without the names that must not leave another way.
	if err := s.keepDomains(name, t.Domains()); err != nil {
		return nil, err
	}
	if err := s.save(name, rec); err != nil {
		return nil, err
	}
	before := s.Tunnel(name)
	s.put(name, rec.Owner, t)

	return before, nil
}

// room counts one more VPN before its tunnel opens, with those that are opening now, and answers what ends that count.
func (s *Service) room() (func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	names, err := s.names()
	if err != nil {
		return nil, err
	}
	if len(names)+s.coming >= tunnel.MaxVPNs {
		return nil, &HostFullError{}
	}
	s.coming++

	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.coming--
	}, nil
}

// hold takes the lock of one name and answers what gives it back.
func (s *Service) hold(name string) func() {
	lock, _ := s.naming.LoadOrStore(name, &sync.Mutex{})
	held, ok := lock.(*sync.Mutex)
	if !ok {
		panic("vpn: the lock of a name is no lock")
	}
	held.Lock()

	return held.Unlock
}

// refusedKey is how Tailscale's answer to a bad auth key starts, which no wait cures.
const refusedKey = "invalid key"

// joined waits until the tailnet takes the device.
func joined(ctx context.Context, t tunnel.Tunnel) error {
	ctx, cancel := context.WithTimeout(ctx, joinWait)
	defer cancel()
	for {
		status := t.Status()
		if status.Up() {
			return nil
		}
		if status.Limit != nil {
			return &LimitError{Err: status.Limit}
		}
		if strings.Contains(status.Reason, refusedKey) {
			return &JoinError{Reason: status.Reason}
		}
		select {
		case <-ctx.Done():
			return &JoinError{Reason: fmt.Sprintf("no answer within %s: %s", joinWait, status.Reason)}
		case <-time.After(joinCheck):
		}
	}
}

// valid refuses what no tunnel can run from, before the tunnel it replaces is touched.
func (s *Service) valid(name string, rec record) error {
	switch rec.Type {
	case models.VPNWireGuard:
		cfg, err := wireguard.Parse(rec.Config)
		if over, ok := errors.AsType[*tunnel.LimitError](err); ok {
			return &LimitError{Err: over}
		}
		if err != nil {
			return &InvalidError{Err: err}
		}
		routes := private(cfg.Routes())
		if len(routes) == 0 {
			return &InvalidError{Err: errors.New("AllowedIPs has no private range, and a VPN here carries private addresses only, never the internet")}
		}
		for _, route := range routes {
			if err := s.carries(route); err != nil {
				return &InvalidError{Err: fmt.Errorf("AllowedIPs: %w", err)}
			}
		}

		for _, host := range cfg.Hosts() {
			// A name is looked up, and judged, each time the tunnel needs its address.
			addr, err := netip.ParseAddr(host)
			if err != nil {
				continue
			}
			if err := s.reach(addr); err != nil {
				return &InvalidError{Err: fmt.Errorf("the Endpoint: %w", err)}
			}
		}

		return s.unshared(name, cfg)
	case models.VPNTailscale:
		if strings.TrimSpace(rec.AuthKey) == "" {
			return &InvalidError{Err: errors.New("a tailscale vpn needs an auth key")}
		}
		if rec.Hostname != "" && !hostnameShape.MatchString(rec.Hostname) {
			return &InvalidError{Err: errors.New("the hostname is not lowercase letters, digits and -, at most 63 of them")}
		}

		return nil
	}

	return &InvalidError{Err: errors.New("the vpn type is not wireguard or tailscale")}
}

// unshared refuses a private key another VPN has, since the other side takes both for one device and answers only the last it heard.
func (s *Service) unshared(name string, cfg wireguard.Config) error {
	names, err := s.names()
	if err != nil {
		return err
	}
	for _, other := range names {
		if other == name {
			continue
		}
		rec, err := s.read(other)
		if err == nil && rec.Type != models.VPNWireGuard {
			continue
		}
		var held wireguard.Config
		if err == nil {
			held, err = wireguard.Parse(rec.Config)
		}
		if err != nil {
			// One file that does not read must not stop every other VPN from being stored.
			s.log.Printf("vpn %s: compare its key: %v", other, err)

			continue
		}
		if held.PublicKey() == cfg.PublicKey() {
			return &KeyInUseError{}
		}
	}

	return nil
}

func (s *Service) open(name string, rec record) (tunnel.Tunnel, error) {
	switch rec.Type {
	case models.VPNWireGuard:
		cfg, err := wireguard.Parse(rec.Config)
		if err != nil {
			return nil, err
		}

		return wireguard.Open(cfg, s.reach, s.log)
	case models.VPNTailscale:
		dir := filepath.Join(s.dir, rec.Device)
		if err := os.MkdirAll(dir, dirPerm); err != nil {
			return nil, fmt.Errorf("create %s: %w", dir, err)
		}

		return tailscale.Open(tailscale.Config{Dir: dir, Hostname: rec.hostname(name), AuthKey: strings.TrimSpace(rec.AuthKey), Changed: func() { s.changedBehind(name) }, Log: s.log})
	}

	return nil, fmt.Errorf("vpn %s has the unknown type %q", name, rec.Type)
}

// leave ends a tunnel for good, and signs a Tailscale device out first. A tailnet that is away keeps the device until its admin removes it.
func (s *Service) leave(t tunnel.Tunnel) error {
	if device, ok := t.(interface{ Leave(context.Context) error }); ok {
		if err := device.Leave(context.Background()); err != nil {
			s.log.Printf("vpn: sign the device out of its tailnet: %v", err)
		}
	}

	return t.Close()
}

// forget deletes a Tailscale device's identity.
func (s *Service) forget(rec record) error {
	if rec.Device == "" {
		return nil
	}

	return os.RemoveAll(filepath.Join(s.dir, rec.Device))
}

// Get reads what the store says about a VPN, and never what it signs in with.
func (s *Service) Get(name string) (models.VPN, error) {
	rec, err := s.read(name)
	if err != nil {
		return models.VPN{}, err
	}

	return rec.public(name), nil
}

// List is every VPN, sorted by name; the readable ones come back beside the error of the rest.
func (s *Service) List() ([]models.VPN, error) {
	names, err := s.names()
	if err != nil {
		return nil, err
	}
	var errs error
	vpns := make([]models.VPN, 0, len(names))
	for _, name := range names {
		vpn, err := s.Get(name)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			errs = errors.Join(errs, &UnreadableError{Name: name, Err: err})

			continue
		}
		vpns = append(vpns, vpn)
	}

	return vpns, errs
}

// Remove ends the tunnel and deletes the VPN once check, run under the lock a grant commits under, allows it.
func (s *Service) Remove(name string, check func() error) error {
	if err := ValidName(name); err != nil {
		return &InvalidError{Err: err}
	}
	defer s.hold(name)()
	rec, t, err := s.drop(name, check)
	if err != nil {
		return err
	}
	if t != nil {
		err = s.leave(t)
	}

	return errors.Join(err, s.forget(rec))
}

func (s *Service) drop(name string, check func() error) (record, tunnel.Tunnel, error) {
	s.write.Lock()
	defer s.write.Unlock()
	rec, err := s.read(name)
	if errors.Is(err, ErrNotFound) {
		return record{}, nil, err
	}
	if err != nil {
		// A file that does not decode is still one to remove.
		s.log.Printf("vpn %s: removed though it cannot be read: %v", name, err)
	}
	if err := check(); err != nil {
		return record{}, nil, err
	}
	if err := os.Remove(s.path(name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return record{}, nil, fmt.Errorf("remove vpn %s: %w", name, err)
	}
	s.mu.Lock()
	t := s.live[name]
	delete(s.live, name)
	delete(s.owners, name)
	delete(s.broken, name)
	s.mu.Unlock()

	return rec, t, store.SyncDir(s.dir)
}

func (s *Service) names() ([]string, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", s.dir, err)
	}
	var names []string
	for _, entry := range entries {
		name, ok := strings.CutSuffix(entry.Name(), ".json")
		// The atomic write leaves a temp file behind on a crash, and a name it could not have is not a VPN.
		if ok && !entry.IsDir() && ValidName(name) == nil {
			names = append(names, name)
		}
	}

	return names, nil
}

func (s *Service) read(name string) (record, error) {
	if err := ValidName(name); err != nil {
		return record{}, &InvalidError{Err: err}
	}
	blob, err := os.ReadFile(s.path(name))
	if errors.Is(err, fs.ErrNotExist) {
		return record{}, models.NotFound(ErrNotFound, fmt.Sprintf("vpn %s not found", name))
	}
	if err != nil {
		return record{}, fmt.Errorf("read vpn %s: %w", name, err)
	}
	// The decoder's error quotes a byte of the file, which may be a byte of the key, so it stays out.
	var rec record
	if err := json.Unmarshal(blob, &rec); err != nil {
		return record{}, fmt.Errorf("decode vpn %s: the file is not valid JSON", name)
	}

	return rec, nil
}

func (s *Service) save(name string, rec record) error {
	blob, err := json.Marshal(rec) //nolint:gosec // G117: this file, mode 0600, is where the secret is kept
	if err != nil {
		return fmt.Errorf("encode vpn %s: %w", name, err)
	}
	if err := store.WriteFile(s.path(name), blob, filePerm); err != nil {
		return fmt.Errorf("write vpn %s: %w", name, err)
	}

	return nil
}

func (s *Service) path(name string) string { return filepath.Join(s.dir, name+".json") }

// domainsPath stays after a remove, since a sandbox may still hold the VPN, until a VPN of the name is set again.
func (s *Service) domainsPath(name string) string { return filepath.Join(s.dir, name+".domains") }

// ownerShape fits an id of whatever calls the API, in either case.
var ownerShape = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// hostnameShape is one label of a DNS name.
var hostnameShape = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

const maxLabel = 63

func (r record) hostname(name string) string {
	if r.Hostname != "" {
		return r.Hostname
	}
	host := "shard-" + name

	return strings.TrimRight(host[:min(len(host), maxLabel)], "-")
}

func (r record) public(name string) models.VPN {
	return models.VPN{Name: name, Type: r.Type, UpdatedAt: r.UpdatedAt, Owner: r.Owner}
}

// ValidName refuses a VPN name that is not one plain lowercase word.
func ValidName(name string) error { return tunnel.ValidName(name) }
