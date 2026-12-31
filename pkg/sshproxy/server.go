// Package sshproxy ends a guest's ssh connection on the host and opens its own to the server, signing with a key the guest never holds.
package sshproxy

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/time/rate"

	"github.com/presmihaylov/shard/pkg/lograte"
)

const (
	// Port is where the proxy listens on the gateway address, which the host sends a sandbox's granted servers to.
	Port = 30022
	// MaxSourceConns bounds the connections one source holds open, each of which holds a login on a server.
	MaxSourceConns = 64
	// MaxSourceChannels bounds the sessions and forwards one source holds open over all its connections: each may buffer
	// 2 MiB each way in the daemon, which a meter holds a connection to.
	MaxSourceChannels = 64
	// MaxChannels is that bound for all sources together.
	MaxChannels = 512
	// loginBurst and loginEvery bound how often one source makes the host log in to a server.
	loginBurst = MaxSourceConns
	loginEvery = time.Second

	// handshakeTimeout bounds the guest's handshake and login, which waits on the login the proxy makes for it.
	handshakeTimeout = 45 * time.Second
	keepaliveEvery   = 30 * time.Second
	keepaliveWait    = 15 * time.Second
	answerWait       = time.Minute
	serverVersion    = "SSH-2.0-OpenSSH_9.9 shard"
)

// Request is one login a guest asks for: the address says who, and the address it dialed says where.
type Request struct {
	Source      netip.Addr
	Destination netip.AddrPort
	User        string
}

// Login is what the proxy signs in with in the guest's place.
type Login struct {
	// Key names the key, which is all a log line says of it.
	Key  string
	Host string
	User string
	// Also are the other names at the address the key is allowed on, as the policy may refuse one of them.
	Also    []string
	Address netip.AddrPort
	Signer  ssh.Signer
	// HostKey is the one key the server may present.
	HostKey ssh.PublicKey
}

// Refusal is a no the guest reads in place of a bare Permission denied.
type Refusal struct{ Reason string }

func (r *Refusal) Error() string { return r.Reason }

// Director says who may log in where. Allowed judges a login already made, and records nothing.
type Director interface {
	// Guest is the sandbox at source, and the names it may have dialed destination by.
	Guest(source netip.Addr, destination netip.AddrPort) (id string, names []string, err error)
	Authorize(ctx context.Context, req Request) (Login, error)
	Allowed(ctx context.Context, source netip.Addr, login Login) (bool, error)
}

// Config is what the proxy serves with.
type Config struct {
	CA       *CA
	Director Director
	Log      *log.Logger
}

// Server proxies every connection its listener accepts, whose local address is where the guest dialed.
type Server struct {
	cfg  Config
	host ssh.Signer
	log  *lograte.Log

	mu       sync.Mutex
	conns    map[*conn]struct{}
	channels map[netip.Addr]int
	open     int
	logins   map[netip.Addr]*rate.Limiter
	slack    int64
	ledgers  map[netip.Addr]*ledger
}

// conn is one guest connection; login is set once it is through.
type conn struct {
	req    Request
	guest  *meter
	login  *Login
	server *ssh.Client
	// metered is the connection under server.
	metered *meter
}

// New makes the host key this daemon's life presents, which the CA signs anew for each connection.
func New(cfg Config) (*Server, error) {
	if cfg.CA == nil || cfg.Director == nil || cfg.Log == nil {
		return nil, errors.New("the ssh proxy needs a CA, a director and a log")
	}
	host, err := newSigner()
	if err != nil {
		return nil, fmt.Errorf("make the ssh proxy's host key: %w", err)
	}

	return &Server{
		cfg: cfg, host: host, log: lograte.New(cfg.Log, "ssh"),
		conns: map[*conn]struct{}{}, channels: map[netip.Addr]int{}, logins: map[netip.Addr]*rate.Limiter{},
		slack: sourceSlack, ledgers: map[netip.Addr]*ledger{},
	}, nil
}

// Serve accepts until ctx ends, then closes every connection and waits for them.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { s.report("close the ssh listener", ln.Close()) })
	defer stop()

	var wg sync.WaitGroup
	defer wg.Wait()
	defer s.closeAll()
	defer cancel()
	for {
		guest, err := ln.Accept()
		if ctx.Err() != nil {
			if guest != nil {
				return guest.Close()
			}

			return nil
		}
		if err != nil {
			return fmt.Errorf("accept an ssh connection: %w", err)
		}
		wg.Go(func() { s.serve(ctx, guest) })
	}
}

// Recheck closes every open connection its sandbox may no longer make.
func (s *Server) Recheck(ctx context.Context) {
	s.mu.Lock()
	open := make(map[*conn]Login, len(s.conns))
	for c := range s.conns {
		if c.login != nil {
			open[c] = *c.login
		}
	}
	s.mu.Unlock()

	for c, held := range open {
		ok, err := s.cfg.Director.Allowed(ctx, c.req.Source, held)
		if ok && err == nil {
			continue
		}
		reason := "it is no longer allowed"
		if err != nil {
			reason = err.Error()
		}
		s.log.Printf(c.req.Source, "ssh: closed the connection of %s to %s@%s: %s", c.req.Source, held.User, held.Host, reason)
		s.hangup(c)
	}
}

func (s *Server) serve(ctx context.Context, guest net.Conn) {
	defer func() { s.report("close a guest's ssh connection", guest.Close()) }()

	source, destination, err := endpoints(guest)
	if err != nil {
		s.report("read an ssh connection's addresses", err)

		return
	}
	c := &conn{req: Request{Source: source, Destination: destination}, guest: newMeter(guest, s.ledger(source))}
	if !s.track(c) {
		s.log.Printf(source, "ssh: refused a connection of %s: it holds %d already", source, MaxSourceConns)

		return
	}
	defer s.untrack(c)

	// An error here is a guest that left, gave up or was refused, which the director recorded.
	down, chans, reqs, err := s.handshake(ctx, c)
	if c.server != nil {
		defer func() { s.report("close a server's ssh connection", c.server.Close()) }()
	}
	if err != nil {
		return
	}
	defer func() { s.report("close a guest's ssh connection", down.Close()) }()

	// The grant may have gone between the login and now, when a recheck did not see this connection yet.
	if ok, err := s.cfg.Director.Allowed(ctx, source, *c.login); err != nil || !ok {
		return
	}
	relay(ctx, down, chans, reqs, c.server, meters{guest: c.guest, server: c.metered}, func() bool { return s.takeChannel(source) }, func() { s.freeChannel(source) })
}

// handshake logs the guest in only once the proxy is logged in to the server, so a refusal reaches the guest as one.
func (s *Server) handshake(ctx context.Context, c *conn) (*ssh.ServerConn, <-chan ssh.NewChannel, <-chan *ssh.Request, error) {
	ctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	if err := c.guest.SetDeadline(time.Now().Add(handshakeTimeout)); err != nil {
		return nil, nil, nil, err
	}

	id, names, err := s.cfg.Director.Guest(c.req.Source, c.req.Destination)
	if err != nil {
		return nil, nil, nil, err
	}
	ca, err := s.cfg.CA.Sandbox(id)
	if err != nil {
		return nil, nil, nil, err
	}
	cert, err := ca.hostCertificate(s.host, names)
	if err != nil {
		return nil, nil, nil, err
	}

	login := s.once(ctx, c)
	cfg := &ssh.ServerConfig{
		ServerVersion: serverVersion,
		NoClientAuth:  true,
		// The address the connection comes from says which sandbox it is, so any key the guest offers is as good as none.
		NoClientAuthCallback: login,
		PublicKeyCallback:    func(meta ssh.ConnMetadata, _ ssh.PublicKey) (*ssh.Permissions, error) { return login(meta) },
	}
	cfg.AddHostKey(cert)
	// A client that reads no certificates sees a plain key, and asks about it as it would for any new server.
	cfg.AddHostKey(s.host)

	down, chans, reqs, err := ssh.NewServerConn(c.guest, cfg)
	if err != nil {
		return nil, nil, nil, err
	}
	if err := c.guest.SetDeadline(time.Time{}); err != nil {
		return nil, nil, nil, errors.Join(err, down.Close())
	}

	return down, chans, reqs, nil
}

// once makes one login per connection: a client that offers five keys must not cost the server five tries, and one
// that changes its user name must not leave the login before it open.
func (s *Server) once(ctx context.Context, c *conn) func(meta ssh.ConnMetadata) (*ssh.Permissions, error) {
	var tried bool
	var refused error

	return func(meta ssh.ConnMetadata) (*ssh.Permissions, error) {
		if tried && meta.User() != c.req.User {
			return nil, errors.New("one connection logs in as one user")
		}
		if tried {
			return nil, refused
		}
		tried = true
		c.req.User = meta.User()
		refused = s.login(ctx, c)

		return nil, refused
	}
}

func (s *Server) login(ctx context.Context, c *conn) error {
	if !s.mayLogin(c.req.Source) {
		s.log.Printf(c.req.Source, "ssh: refused a login of %s: it logs in too often", c.req.Source)

		return told("this sandbox logs in to servers too often: wait a minute", errors.New("too many logins"))
	}
	login, err := s.cfg.Director.Authorize(ctx, c.req)
	if err != nil {
		if refusal, ok := errors.AsType[*Refusal](err); ok {
			return told(refusal.Reason, err)
		}
		s.log.Printf(c.req.Source, "ssh: %s as %q to %s: %v", c.req.Source, c.req.User, c.req.Destination, err)

		return told("the login could not be checked; ask the server administrator to read the shard daemon log", err)
	}

	server, metered, err := dial(ctx, login, c.guest.ledger)
	if err != nil {
		s.log.Printf(c.req.Source, "ssh: %s to %s@%s with key %s: %v", c.req.Source, login.User, login.Host, login.Key, err)

		return told(err.Error(), err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c.server, c.metered, c.login = server, metered, &login

	return nil
}

// told is a refusal the guest's client prints, which a plain auth error is not.
func told(text string, err error) error {
	return &ssh.BannerError{Err: err, Message: "shard: " + text + "\r\n"}
}

func (s *Server) track(c *conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	held := 0
	for other := range s.conns {
		if other.req.Source == c.req.Source {
			held++
		}
	}
	if held >= MaxSourceConns {
		return false
	}
	s.conns[c] = struct{}{}

	return true
}

// ledger is what the connections of source share. The addresses are the sandboxes' own range, so the map stays small.
func (s *Server) ledger(source netip.Addr) *ledger {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.ledgers[source]
	if !ok {
		l = newLedger(s.slack)
		s.ledgers[source] = l
	}

	return l
}

// mayLogin counts one login of source. The addresses are the sandboxes' own range, so the map stays small.
func (s *Server) mayLogin(source netip.Addr) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	limit, ok := s.logins[source]
	if !ok {
		limit = rate.NewLimiter(rate.Every(loginEvery), loginBurst)
		s.logins[source] = limit
	}

	return limit.Allow()
}

func (s *Server) takeChannel(source netip.Addr) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.channels[source] >= MaxSourceChannels || s.open >= MaxChannels {
		return false
	}
	s.channels[source]++
	s.open++

	return true
}

func (s *Server) freeChannel(source netip.Addr) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.open--
	s.channels[source]--
	if s.channels[source] == 0 {
		delete(s.channels, source)
	}
}

func (s *Server) untrack(c *conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.conns, c)
}

func (s *Server) closeAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for c := range s.conns {
		s.hangup(c)
	}
}

// hangup closes both sides, as a relay that waits on one does not see the other close.
func (s *Server) hangup(c *conn) {
	s.report("close a guest's ssh connection", c.guest.Close())
	if c.server != nil {
		s.report("close a server's ssh connection", c.server.Close())
	}
}

// report keeps a close that failed for a reason other than the other side having closed first.
func (s *Server) report(what string, err error) {
	if err == nil || ended(err) {
		return
	}
	s.cfg.Log.Printf("ssh: %s: %v", what, err)
}

func endpoints(c net.Conn) (netip.Addr, netip.AddrPort, error) {
	source, err := netip.ParseAddrPort(c.RemoteAddr().String())
	if err != nil {
		return netip.Addr{}, netip.AddrPort{}, err
	}
	destination, err := netip.ParseAddrPort(c.LocalAddr().String())
	if err != nil {
		return netip.Addr{}, netip.AddrPort{}, err
	}

	return source.Addr().Unmap(), netip.AddrPortFrom(destination.Addr().Unmap(), destination.Port()), nil
}
