package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/sshproxy"
	"github.com/presmihaylov/shard/services/egress"
	"github.com/presmihaylov/shard/services/network"
	"github.com/presmihaylov/shard/services/sshkey"
	"github.com/presmihaylov/shard/services/supervisor"
)

// SSHKeys is the part of sshkey.Store a create and a grant read.
type SSHKeys interface {
	Get(name string) (models.SSHKey, error)
	Freeze(fn func() error) error
}

// SSHKeyStore is the part of sshkey.Store the key verbs drive.
type SSHKeyStore interface {
	SSHKeys
	List() ([]models.SSHKey, error)
	Signer(name string) (models.SSHKey, ssh.Signer, error)
	Create(name string, check func() error) (models.SSHKey, error)
	Set(name, private string, check func(held bool, servers []models.SSHServer) error) (models.SSHKey, error)
	Allow(name string, server models.SSHServer, check func() error) (models.SSHKey, error)
	Disallow(name string, server models.SSHServer) (models.SSHKey, error)
	Remove(name string, check func() error) error
}

// Reach finds the addresses the host may open a connection to for a name, which no private or host address is.
type Reach interface {
	Reach(ctx context.Context, host string) ([]netip.Addr, error)
}

// CreateSSHKeyRequest names a key the host makes.
type CreateSSHKeyRequest struct {
	Name string `json:"name" minLength:"1"`
}

// SSHKeyRequest is the body of a key PUT. The private key crosses the socket here and nowhere else.
type SSHKeyRequest struct {
	PrivateKey string `json:"private_key" minLength:"1" doc:"The private key file whole, from its BEGIN line to its END line. A key with a passphrase is refused."`
	Force      bool   `json:"force,omitempty" doc:"Replace the key even when a server it is allowed on does not accept the new one."`
}

// SSHHostRequest is the server a host key scan asks.
type SSHHostRequest struct {
	Host string `json:"host" minLength:"1" doc:"A host name or an IPv4 address."`
	Port int    `json:"port,omitempty" minimum:"0" maximum:"65535" doc:"Absent or 0 is 22."`
}

// SSHHostKey is what a server proved itself with.
type SSHHostKey struct {
	HostKey     string `json:"host_key" doc:"The server's public key. Pass it on when you allow the server, once you know it is the right one."`
	Fingerprint string `json:"fingerprint"`
}

// SSHLogin is one user on one server.
type SSHLogin struct {
	User string `json:"user" minLength:"1"`
	Host string `json:"host" minLength:"1" doc:"A host name or an IPv4 address, spelled the way the sandbox will dial it."`
	Port int    `json:"port,omitempty" minimum:"0" maximum:"65535" doc:"Absent or 0 is 22. 80 and 443 are for web traffic and are refused."`
}

// SSHServerRequest is the body that allows a key on a server.
type SSHServerRequest struct {
	SSHLogin
	HostKey string `json:"host_key" minLength:"1" doc:"The server's public key, as POST /v0/ssh-host-keys/scan answers it, or its fingerprint, SHA256:... Any other key the server presents is refused."`
}

func (l SSHLogin) server() (models.SSHServer, error) {
	server, err := sshkey.Canonical(models.SSHServer{User: l.User, Host: l.Host, Port: l.Port})
	if err != nil {
		return models.SSHServer{}, &RequestError{Err: err}
	}

	return server, nil
}

// SSHKeyView is a key and the sandboxes that hold it, read from the records on every ask.
type SSHKeyView struct {
	models.SSHKey
	Sandboxes []string `json:"sandboxes"`
}

// ValidSSHKeyName lets a client refuse a spelling before it asks the daemon.
func ValidSSHKeyName(name string) error { return sshkey.ValidName(name) }

// ParseSSHServer reads user@host or user@host:port, for a client that takes it as one word.
func ParseSSHServer(text string) (SSHLogin, error) {
	server, err := sshkey.ParseServer(text)

	return SSHLogin{User: server.User, Host: server.Host, Port: server.Port}, err
}

// SSHKeyHolders names the sandboxes whose record grants the key.
func SSHKeyHolders(repo Reader, name string) ([]string, error) {
	sandboxes, unreadable := repo.List()
	var holders []string
	for _, sb := range sandboxes {
		if slices.Contains(sb.SSHKeys, name) {
			holders = append(holders, nameOf(sb.ID, sb))
		}
	}
	if unreadable != nil {
		return holders, &CauseError{Text: "cannot tell which sandboxes hold the ssh key", Err: unreadable}
	}

	return holders, nil
}

func (s *Stores) keyView(key models.SSHKey, err error) (SSHKeyView, error) {
	if err != nil {
		return SSHKeyView{}, keyRefused(err)
	}
	holders, err := SSHKeyHolders(s.cfg.Repo, key.Name)

	return SSHKeyView{SSHKey: key, Sandboxes: holders}, err
}

// keyRefused makes a request the store refused for what it was sent the caller's fault.
func keyRefused(err error) error {
	if _, ok := errors.AsType[*sshkey.InvalidError](err); ok {
		return &RequestError{Err: err}
	}
	return err
}

// SSHKeys lists every key; the readable ones come back beside the error of the rest.
func (s *Stores) SSHKeys() ([]SSHKeyView, error) {
	keys, unreadable := s.cfg.SSHKeys.List()
	views := make([]SSHKeyView, 0, len(keys))
	for _, key := range keys {
		view, err := s.keyView(key, nil)
		if err != nil {
			return nil, err
		}
		views = append(views, view)
	}

	return views, unreadable
}

// SSHKey is one key, its servers and its holders.
func (s *Stores) SSHKey(name string) (SSHKeyView, error) {
	return s.keyView(s.cfg.SSHKeys.Get(name))
}

// CreateSSHKey makes a key on the host and answers its public half, which the servers must be given.
func (s *Stores) CreateSSHKey(name string) (SSHKeyView, error) {
	return s.keyView(s.cfg.SSHKeys.Create(name, func() error { return s.nameFree(name) }))
}

// nameFree refuses to reuse the name of a key removed with --force while a sandbox still holds it, which would get the new key unasked.
func (s *Stores) nameFree(name string) error {
	holders, err := SSHKeyHolders(s.cfg.Repo, name)
	if err != nil {
		return err
	}
	if len(holders) != 0 {
		return &HeldError{Subject: "ssh key " + name, Verb: "still granted to", Noun: "sandbox", Users: holders, Fix: "ungrant it first: those sandboxes hold the removed key of this name"}
	}

	return nil
}

// SetSSHKey stores a key the caller has, or replaces one once every server it is allowed on takes the new one.
func (s *Stores) SetSSHKey(ctx context.Context, name string, req SSHKeyRequest) (SSHKeyView, error) {
	signer, err := sshkey.Parse(req.PrivateKey)
	if err != nil {
		return SSHKeyView{}, &RequestError{Err: err}
	}
	held, err := s.cfg.SSHKeys.Get(name)
	if err != nil && !errors.Is(err, sshkey.ErrNotFound) {
		return SSHKeyView{}, keyRefused(err)
	}
	if !req.Force {
		if err := s.tryAll(ctx, held.Servers, signer); err != nil {
			return SSHKeyView{}, err
		}
	}

	// The logins ran outside the store's lock, so a server allowed meanwhile was not tried.
	return s.keyView(s.cfg.SSHKeys.Set(name, req.PrivateKey, func(exists bool, servers []models.SSHServer) error {
		if !exists {
			return s.nameFree(name)
		}
		if !req.Force && !slices.Equal(servers, held.Servers) {
			return &RequestError{Err: fmt.Errorf("the servers of ssh key %s changed while the new key was tried on them: try again", name)}
		}

		return nil
	}))
}

// tryAll logs in to every server at once and answers for the first of them that refuses.
func (s *Stores) tryAll(ctx context.Context, servers []models.SSHServer, signer ssh.Signer) error {
	errs := make([]error, len(servers))
	var wg sync.WaitGroup
	for i, server := range servers {
		wg.Go(func() { errs[i] = s.try(ctx, server, signer) })
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return &CauseError{Text: "nothing changed", Err: err}
		}
	}

	return nil
}

// try logs in to a server and out again.
func (s *Stores) try(ctx context.Context, server models.SSHServer, signer ssh.Signer) error {
	host, err := sshkey.ParseHostKey(server.HostKey)
	if err != nil {
		return &RequestError{Err: err}
	}

	return s.reach(ctx, server.Host, func(addr netip.Addr) error {
		client, err := sshproxy.Dial(ctx, sshproxy.Login{
			Host: server.Host, User: server.User, Signer: signer, HostKey: host,
			Address: netip.AddrPortFrom(addr, uint16(server.Port)), //nolint:gosec // Canonical bounds the port
		})
		if err != nil {
			return err
		}
		if err := client.Close(); err != nil {
			return fmt.Errorf("log out of %s: %w", server, err)
		}

		return nil
	})
}

// reach tries each address of host until one answers as an ssh server; what that one says stands.
func (s *Stores) reach(ctx context.Context, host string, dial func(netip.Addr) error) error {
	addrs, err := s.cfg.Reach.Reach(ctx, host)
	if _, private := errors.AsType[*egress.PrivateHostError](err); private {
		return &RequestError{Err: err}
	}
	if err != nil {
		return &sshproxy.UnreachableError{Host: host, Err: err}
	}
	for _, addr := range addrs {
		err = dial(addr)
		if _, silent := errors.AsType[*sshproxy.UnreachableError](err); !silent {
			return err
		}
	}

	return err
}

// ScanSSHHost asks a server for its host key, which whoever asks must check against what they know of the server.
func (s *Stores) ScanSSHHost(ctx context.Context, req SSHHostRequest) (SSHHostKey, error) {
	keys, err := s.hostKeys(ctx, SSHLogin{User: "scan", Host: req.Host, Port: req.Port}, func(ssh.PublicKey) bool { return true })
	if err != nil {
		return SSHHostKey{}, err
	}

	return SSHHostKey{HostKey: sshproxy.AuthorizedKey(keys[0]), Fingerprint: ssh.FingerprintSHA256(keys[0])}, nil
}

func (s *Stores) hostKeys(ctx context.Context, login SSHLogin, enough func(ssh.PublicKey) bool) ([]ssh.PublicKey, error) {
	server, err := login.server()
	if err != nil {
		return nil, err
	}
	var keys []ssh.PublicKey
	err = s.reach(ctx, server.Host, func(addr netip.Addr) error {
		keys, err = sshproxy.HostKeys(ctx, server.Host, netip.AddrPortFrom(addr, uint16(server.Port)), enough) //nolint:gosec // Canonical bounds the port

		return err
	})

	return keys, err
}

// AllowSSHServer lets a key log in to one more server, once it did: nothing is stored for a login that does not work.
func (s *Stores) AllowSSHServer(ctx context.Context, name string, req SSHServerRequest) (SSHKeyView, error) {
	server, err := req.server()
	if err != nil {
		return SSHKeyView{}, err
	}
	tried, signer, err := s.cfg.SSHKeys.Signer(name)
	if err != nil {
		return SSHKeyView{}, keyRefused(err)
	}
	if server.HostKey, err = s.hostKey(ctx, req); err != nil {
		return SSHKeyView{}, err
	}
	if err := s.try(ctx, server, signer); err != nil {
		return SSHKeyView{}, err
	}

	view, err := s.keyView(s.cfg.SSHKeys.Allow(name, server, func() error {
		current, err := s.cfg.SSHKeys.Get(name)
		if err != nil {
			return err
		}
		if current.PublicKey != tried.PublicKey {
			return &RequestError{Err: fmt.Errorf("ssh key %s was replaced while %s was checked, so nothing changed: run it again", name, server)}
		}

		return s.serverFree(name, server)
	}))
	if err != nil {
		return SSHKeyView{}, err
	}

	return view, s.enforce(ctx, view, "is stored, but its sandboxes cannot use the server yet")
}

// hostKey is the key the caller expects in full, which a fingerprint picks from the ones the server has.
func (s *Stores) hostKey(ctx context.Context, req SSHServerRequest) (string, error) {
	if !strings.HasPrefix(req.HostKey, "SHA256:") {
		key, err := sshkey.ParseHostKey(req.HostKey)
		if err != nil {
			return "", &RequestError{Err: err}
		}

		return sshproxy.AuthorizedKey(key), nil
	}
	expected := func(key ssh.PublicKey) bool { return ssh.FingerprintSHA256(key) == req.HostKey }
	keys, err := s.hostKeys(ctx, req.SSHLogin, expected)
	if err != nil {
		return "", err
	}
	if last := keys[len(keys)-1]; expected(last) {
		return sshproxy.AuthorizedKey(last), nil
	}
	got := make([]string, 0, len(keys))
	for _, key := range keys {
		got = append(got, ssh.FingerprintSHA256(key))
	}

	return "", &sshproxy.HostKeyError{Host: req.Host, Want: req.HostKey, Got: got}
}

// serverFree refuses a server another key of the same sandbox logs in to as the same user, since ssh would not say which key is meant.
func (s *Stores) serverFree(name string, server models.SSHServer) error {
	sandboxes, unreadable := s.cfg.Repo.List()
	if unreadable != nil {
		return &CauseError{Text: "cannot tell which sandboxes hold the ssh key", Err: unreadable}
	}
	for _, sb := range sandboxes {
		if !slices.Contains(sb.SSHKeys, name) {
			continue
		}
		for _, other := range sb.SSHKeys {
			if other == name {
				continue
			}
			key, err := s.cfg.SSHKeys.Get(other)
			if errors.Is(err, sshkey.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if slices.ContainsFunc(key.Servers, server.Same) {
				return sharedServer(nameOf(sb.ID, sb), other, name, server)
			}
		}
	}

	return nil
}

func sharedServer(sandbox, one, other string, server models.SSHServer) error {
	return &RequestError{Err: fmt.Errorf("sandbox %s would hold two ssh keys for %s, %s and %s, and ssh does not say which one it means: keep only one of them", sandbox, server, one, other)}
}

// DisallowSSHServer takes a server off a key and ends the connections open to it.
func (s *Stores) DisallowSSHServer(ctx context.Context, name string, req SSHLogin) (SSHKeyView, error) {
	server, err := req.server()
	if err != nil {
		return SSHKeyView{}, err
	}
	key, err := s.cfg.SSHKeys.Disallow(name, server)
	if err != nil {
		return SSHKeyView{}, keyRefused(err)
	}
	// Before the holders are read: a record that can't be must not leave the sessions of the others open.
	if err := s.reapplyAll(ctx); err != nil {
		return SSHKeyView{}, &CauseError{Text: "ssh key " + name + " no longer signs for the server, but the host rules are as they were", Err: err}
	}

	return s.keyView(key, nil)
}

// RemoveSSHKey refuses while a sandbox holds the key, unless force, which ends every connection made with it.
func (s *Stores) RemoveSSHKey(ctx context.Context, name string, force bool) error {
	view := SSHKeyView{SSHKey: models.SSHKey{Name: name}}
	err := s.cfg.SSHKeys.Remove(name, func() error {
		holders, err := SSHKeyHolders(s.cfg.Repo, name)
		if force {
			view.Sandboxes = append(holders, unreadableHolders(err)...)

			return nil
		}
		if ids := unreadableHolders(err); ids != nil {
			return &HeldError{Subject: "ssh key " + name, Verb: "possibly granted to", Noun: "sandbox", Users: append(holders, ids...), Fix: unreadableFix(ids) + ", or pass --force"}
		}
		if err != nil {
			return err
		}
		if len(holders) != 0 {
			return &HeldError{Subject: "ssh key " + name, Verb: "granted to", Noun: "sandbox", Users: holders, Fix: "ungrant it first, remove the sandbox, or pass --force"}
		}

		return nil
	})
	if err != nil {
		return keyRefused(err)
	}

	return s.enforce(ctx, view, "is removed, but the host rules are as they were")
}

// enforce puts a key's change on the host and on the open connections; a key no sandbox holds changes neither.
func (s *Stores) enforce(ctx context.Context, view SSHKeyView, failed string) error {
	if len(view.Sandboxes) == 0 {
		return nil
	}
	if err := s.reapplyAll(ctx); err != nil {
		return &CauseError{Text: "ssh key " + view.Name + " " + failed, Err: err}
	}

	return nil
}

// checkSSHKeys refuses keys that do not exist, and two that log in to one server as one user.
func (s *Service) checkSSHKeys(sandbox string, names []string) error {
	owner := map[models.SSHServer]string{}
	for i, name := range names {
		if slices.Contains(names[:i], name) {
			return &RequestError{Err: fmt.Errorf("ssh key %s is given twice", name)}
		}
		key, err := s.cfg.SSHKeys.Get(name)
		if errors.Is(err, sshkey.ErrNotFound) {
			return &RequestError{Err: fmt.Errorf("ssh key %s does not exist: run shard ssh-key create %s first", name, name)}
		}
		if err != nil {
			return keyRefused(err)
		}
		for _, server := range key.Servers {
			server.HostKey = ""
			if other, taken := owner[server]; taken {
				return sharedServer(sandbox, other, name, server)
			}
			owner[server] = name
		}
	}

	return nil
}

// frozenSSHKeys runs fn while no key changes its servers, once the names pass; a sandbox with no key asks nothing of the store.
func (s *Service) frozenSSHKeys(sandbox string, names []string, fn func() error) error {
	if len(names) == 0 {
		return fn()
	}

	return s.cfg.SSHKeys.Freeze(func() error {
		if err := s.checkSSHKeys(sandbox, names); err != nil {
			return err
		}

		return fn()
	})
}

// GrantSSHKey lets a sandbox log in with a key at once, whatever state it is in: the guest is given nothing but the proxy's CA.
func (s *Service) GrantSSHKey(ctx context.Context, ref, name string) (models.Sandbox, error) {
	id, sb, unlock, err := s.hold(ctx, ref)
	if err != nil {
		return models.Sandbox{}, err
	}
	defer unlock()
	if slices.Contains(sb.SSHKeys, name) {
		// The grant before may have failed to reach the guest.
		return sb, s.vouchRunning(ctx, id, sb.State)
	}
	// A key removed with --force leaves its name behind, which is no reason to refuse another.
	held := slices.DeleteFunc(slices.Clone(sb.SSHKeys), func(other string) bool {
		_, err := s.cfg.SSHKeys.Get(other)

		return errors.Is(err, sshkey.ErrNotFound)
	})
	err = s.frozenSSHKeys(nameOf(id, sb), append(held, name), func() error {
		return s.writeSSHKeys(id, func(keys []string) []string { return append(keys, name) })
	})
	if err != nil {
		return models.Sandbox{}, err
	}
	if err := s.cfg.Network.Reapply(ctx, id); uncutOnly(err) != nil {
		revert := s.writeSSHKeys(id, func(keys []string) []string { return without(keys, name) })
		// A login that landed in between was allowed then, and this ends it.
		revert = errors.Join(revert, uncutOnly(s.cfg.Network.Reapply(ctx, id)))

		return models.Sandbox{}, fmt.Errorf("the host did not take the rules of ssh key %s, so it is not granted: %w", name, errors.Join(err, revert))
	}
	if err := s.vouchRunning(ctx, id, sb.State); err != nil {
		return models.Sandbox{}, err
	}

	return s.record(id)
}

// vouchRunning is vouchSSH for a sandbox that runs; any other gets it when it starts or resumes.
func (s *Service) vouchRunning(ctx context.Context, id string, state models.State) error {
	if state != models.StateRunning {
		return nil
	}

	return s.vouchSSH(ctx, id)
}

// UngrantSSHKey takes a key off a sandbox and ends the connections it made with it.
func (s *Service) UngrantSSHKey(ctx context.Context, ref, name string) (models.Sandbox, error) {
	if err := sshkey.ValidName(name); err != nil {
		return models.Sandbox{}, &RequestError{Err: err}
	}
	id, sb, unlock, err := s.hold(ctx, ref)
	if err != nil {
		return models.Sandbox{}, err
	}
	defer unlock()
	if slices.Contains(sb.SSHKeys, name) {
		if err := s.writeSSHKeys(id, func(keys []string) []string { return without(keys, name) }); err != nil {
			return models.Sandbox{}, err
		}
	}
	// Also for a key it does not hold: the ungrant before may have failed here.
	if err := s.cfg.Network.Reapply(ctx, id); uncutOnly(err) != nil {
		return models.Sandbox{}, &CauseError{Text: "the ssh key is off the sandbox, but the host rules are as they were", Err: err}
	}

	return s.record(id)
}

func (s *Service) writeSSHKeys(id string, change func([]string) []string) error {
	return s.cfg.Repo.Update(id, func(sb *models.Sandbox) error {
		sb.SSHKeys = change(sb.SSHKeys)
		if len(sb.SSHKeys) == 0 {
			sb.SSHKeys = nil
		}

		return nil
	})
}

func without(names []string, name string) []string {
	return slices.DeleteFunc(slices.Clone(names), func(held string) bool { return held == name })
}

// uncutOnly drops the error of rules the host took whose open flows it did not cut, since the ssh proxy ends its own.
func uncutOnly(err error) error {
	if _, uncut := errors.AsType[*network.UncutError](err); uncut {
		return nil
	}

	return err
}

// chained says the host holds rules for the sandbox that a new address must be written into.
func chained(sb models.Sandbox) bool {
	return egress.Fronted(sb) || len(sb.SSHKeys) != 0
}

const (
	// knownHosts is the system-wide file, so every user of the sandbox trusts the proxy and no user's own file changes.
	knownHosts = "/etc/ssh/ssh_known_hosts"
	// maxKnownHosts bounds what is read of the guest's file, which the guest may have made any size.
	maxKnownHosts = 1 << 20
	copiedWait    = 30 * time.Second
)

// vouchSSH makes the guest trust the ssh proxy, before anything in it can dial a server; a sandbox with no key is left alone.
func (s *Service) vouchSSH(ctx context.Context, id string) error {
	sb, err := s.cfg.Repo.Get(id)
	if err != nil {
		return err
	}
	if len(sb.SSHKeys) == 0 {
		return nil
	}

	return s.vouched(id, sb, s.writeKnownHosts(ctx, id, true))
}

// vouchCopied is vouchSSH for a disk that came from another sandbox, whose CA must go even when the copy has no key.
func (s *Service) vouchCopied(ctx context.Context, id string) error {
	sb, err := s.cfg.Repo.Get(id)
	if err != nil {
		return err
	}

	// A guest that does not answer must not hold a copy nobody gave a key to.
	ctx, cancel := context.WithTimeout(ctx, copiedWait)
	defer cancel()

	return s.vouched(id, sb, s.writeKnownHosts(ctx, id, len(sb.SSHKeys) != 0))
}

func (s *Service) vouched(id string, sb models.Sandbox, err error) error {
	if err == nil {
		return nil
	}

	return &CauseError{Text: fmt.Sprintf("sandbox %s is running, but shard could not set which ssh servers its clients trust; start it again", nameOf(id, sb)), Err: err}
}

func (s *Service) writeKnownHosts(ctx context.Context, id string, trust bool) error {
	held, err := s.readKnownHosts(ctx, id)
	if err != nil {
		return err
	}
	want := sshproxy.WithoutCA(held)
	if trust {
		root, err := s.cfg.SSHCA()
		if err != nil {
			return err
		}
		ca, err := root.Sandbox(id)
		if err != nil {
			return err
		}
		want = ca.KnownHosts(held)
	}
	if want == held {
		return nil
	}
	conn, err := s.rootFiles(ctx, id)
	if err != nil {
		return err
	}
	header := supervisor.FileHeader{Path: knownHosts, Size: int64(len(want)), Mode: DefaultFileMode, Parents: true}
	err = supervisor.Put(conn, header, strings.NewReader(want))

	return errors.Join(err, conn.Close())
}

func (s *Service) readKnownHosts(ctx context.Context, id string) (string, error) {
	conn, err := s.rootFiles(ctx, id)
	if err != nil {
		return "", err
	}
	stat, body, err := supervisor.Get(conn, knownHosts)
	var missing *supervisor.FileError
	if errors.As(err, &missing) && missing.Code == supervisor.FileNotFound {
		// The exec says again what the reply said already.
		_ = conn.Close() //nolint:errcheck // see above

		return "", nil
	}
	if err != nil {
		return "", errors.Join(err, conn.Close())
	}
	if stat.Size > maxKnownHosts {
		_ = conn.Close() //nolint:errcheck // the exec ends unread

		return "", fmt.Errorf("%s in the sandbox is %d bytes, and shard adds its line to one of at most %d", knownHosts, stat.Size, maxKnownHosts)
	}
	held, err := io.ReadAll(io.LimitReader(body, maxKnownHosts))

	return string(held), errors.Join(err, conn.Close())
}

// rootFiles is a files exec that waits for no admission, since the verb that asks holds the sandbox.
func (s *Service) rootFiles(ctx context.Context, id string) (supervisor.FilesConn, error) {
	return supervisor.OpenFiles(ctx, func(ctx context.Context, spec models.ExecSpec) (models.ExitStatus, error) {
		return s.cfg.Provider.Exec(ctx, id, spec)
	}, "0")
}
