// Package sshd serves ssh connections into sandboxes over the exec path, with one host key for the whole daemon.
package sshd

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/ssh"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/sandbox"
)

const (
	// handshakeBudget bounds a client that opened the stream and never finished the key exchange.
	handshakeBudget = 30 * time.Second
	// serverVersion starts as OpenSSH's does, since its client sends unreadRequest to no other server.
	serverVersion = "SSH-2.0-OpenSSH_9.9 shard"
	// maxUser is past any name a passwd file holds.
	maxUser = 255
	// maxOpenData is past any forward's destination; the library keeps what a channel opened with for the channel's life.
	maxOpenData = 1 << 10
)

// Sandboxes is the part of the sandbox service an ssh connection drives.
type Sandboxes interface {
	CreateExec(ctx context.Context, ref string, req sandbox.ExecRequest) (models.Exec, error)
	Attach(ctx context.Context, ref, execID string, streams sandbox.Streams) (sandbox.Attached, error)
	ResizeExec(ctx context.Context, ref, execID string, size sandbox.TerminalSize) error
	KillExec(ctx context.Context, ref, execID, signal string) error
	HangUpExec(ctx context.Context, ref, execID string) error
	BreakExecOutput(ctx context.Context, ref, execID string) error
	DeleteExec(ctx context.Context, ref, execID string) error
	DialPort(ctx context.Context, ref string, port uint16) (net.Conn, error)
}

// Server answers ssh connections, each into the one sandbox its caller names.
type Server struct {
	sandboxes Sandboxes
	keys      HostKeys
	config    *ssh.ServerConfig
	report    func(string)

	connections *quota
	forwards    *quota
	inbound     *inbound

	probeEvery, goneAfter time.Duration
}

// New makes a server that presents keys and reports what went wrong after a client could be told.
func New(keys HostKeys, sandboxes Sandboxes, report func(string)) *Server {
	// The route that hands a connection over checked the token already, so ssh itself asks for nothing.
	config := &ssh.ServerConfig{NoClientAuth: true, NoClientAuthCallback: checkUser, ServerVersion: serverVersion}
	config.AddHostKey(keys.Ed25519)
	config.AddHostKey(keys.MLDSA)

	return &Server{
		sandboxes: sandboxes, keys: keys, config: config, report: report,
		connections: newQuota("ssh connections", maxTokenConnections, maxSandboxConnections, maxConnections),
		forwards:    newQuota("ssh forwards", maxTokenForwards, maxSandboxForwards, maxAllForwards),
		inbound:     newInbound(maxSandboxInbound, maxInbound),
		probeEvery:  probeEvery, goneAfter: goneAfter,
	}
}

func checkUser(conn ssh.ConnMetadata) (*ssh.Permissions, error) {
	if len(conn.User()) > maxUser {
		return nil, fmt.Errorf("the user name is over %d bytes long", maxUser)
	}
	if !utf8.ValidString(conn.User()) {
		return nil, errors.New("the user name is not UTF-8")
	}

	return nil, nil
}

// HostKey is the Ed25519 host key as one authorized_keys line, which a client pins in its known_hosts.
func (s *Server) HostKey() string { return keyLine(s.keys.Ed25519) }

// MLDSAHostKey is the same line for the ML-DSA host key.
func (s *Server) MLDSAHostKey() string { return keyLine(s.keys.MLDSA) }

func keyLine(signer ssh.Signer) string {
	line := ssh.MarshalAuthorizedKey(signer.PublicKey())

	return string(line[:len(line)-1])
}

// Options is what one connection reaches and how its refusals read.
type Options struct {
	// Sandbox is the sandbox every session and forward of the connection lands in.
	Sandbox string
	// Token names the token the connection came with, for its share of the forwards; empty for root on the socket.
	Token string
	// Explain is the text a refusal shows the client, so a remote one reads no host detail.
	Explain func(error) string
}

// connection is one client's ssh connection and the channels it opened.
type connection struct {
	srv  *Server
	opts Options
	user string
	ctx  context.Context

	in       *intake
	sessions chan struct{}
	forwards chan struct{}
	// env is how many bytes of environment its sessions hold.
	env atomic.Int64
	// noMoreSessions is the client's promise that it opens no other session, which a later open breaks.
	noMoreSessions atomic.Bool
	// hadSession belongs to the loop over channel opens.
	hadSession bool
}

// Serve speaks ssh over conn until the client leaves or ctx ends, and returns once every channel it opened has ended.
func (s *Server) Serve(ctx context.Context, conn net.Conn, opts Options) (err error) {
	ctx, end := context.WithCancelCause(ctx)
	cancel := func() { end(nil) }
	in := s.inbound.track(conn, opts.Sandbox, end)
	defer s.inbound.forget(in)
	closed := make(chan error, 1)
	// Closing the stream is what ends the reads the library and every channel wait in.
	context.AfterFunc(ctx, func() { closed <- conn.Close() })
	defer func() {
		cancel()
		err = errors.Join(err, quiet(<-closed))
		if overHeld, ok := errors.AsType[*heldError](context.Cause(ctx)); ok {
			err = errors.Join(err, overHeld)
		}
		if left, ok := errors.AsType[*goneError](context.Cause(ctx)); ok {
			err = errors.Join(err, left)
		}
	}()

	if err := conn.SetDeadline(time.Now().Add(handshakeBudget)); err != nil {
		return fmt.Errorf("bound the ssh handshake: %w", err)
	}
	sconn, chans, reqs, err := ssh.NewServerConn(in, s.config)
	if err != nil {
		return fmt.Errorf("ssh handshake: %w", err)
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return errors.Join(fmt.Errorf("lift the ssh handshake bound: %w", err), quiet(sconn.Close()))
	}

	c := &connection{
		srv:      s,
		opts:     opts,
		user:     sconn.User(),
		ctx:      ctx,
		in:       in,
		sessions: make(chan struct{}, maxSessions),
		forwards: make(chan struct{}, maxForwards),
	}

	var wg sync.WaitGroup
	global, opens := in.consume(), in.consume()
	wg.Go(func() { each(global, reqs, payloadOf, c.globalRequest) })
	wg.Go(func() { c.probe(sconn) })
	each(opens, chans, func(ch ssh.NewChannel) int { return len(ch.ExtraData()) }, func(ch ssh.NewChannel) { c.open(ch, &wg) })
	// The library closed the channel list, so the connection is gone; the cancel ends every attach still waiting.
	cancel()
	wg.Wait()

	return nil
}

func payloadOf(req *ssh.Request) int { return len(req.Payload) }

func (c *connection) open(ch ssh.NewChannel, wg *sync.WaitGroup) {
	if len(ch.ExtraData()) > maxOpenData {
		c.reject(ch, ssh.Prohibited, fmt.Sprintf("a channel opens with at most %d bytes of its own data", maxOpenData))

		return
	}

	switch ch.ChannelType() {
	case "session":
		c.openSession(ch, wg)
	case "direct-tcpip":
		c.openForward(ch, wg)
	default:
		c.reject(ch, ssh.UnknownChannelType, "shard opens only sessions and -L forwards to the sandbox's loopback")
	}
}

func (c *connection) openSession(ch ssh.NewChannel, wg *sync.WaitGroup) {
	// The library loses the order of an open and the promise after it, so the first session always passes.
	if c.noMoreSessions.Load() && c.hadSession {
		c.reject(ch, ssh.Prohibited, "this connection promised no more sessions")

		return
	}
	c.hadSession = true
	if !acquire(c.sessions) {
		c.reject(ch, ssh.ResourceShortage, fmt.Sprintf("this connection has %d sessions open already", maxSessions))

		return
	}

	streams := c.streamsOf()
	channel, reqs, err := ch.Accept()
	if err != nil {
		streams.stop()
		<-c.sessions
		c.srv.report(fmt.Sprintf("ssh: sandbox %s: accept a session: %v", c.opts.Sandbox, err))

		return
	}
	wg.Go(func() {
		defer func() { <-c.sessions }()
		c.serveSession(channel, reqs, streams)
	})
}

func (c *connection) reject(ch ssh.NewChannel, reason ssh.RejectionReason, message string) {
	if err := ch.Reject(reason, message); err != nil {
		c.srv.report(fmt.Sprintf("ssh: sandbox %s: refuse a %s channel: %v", c.opts.Sandbox, ch.ChannelType(), err))
	}
}

// globalRequest refuses every remote forward, and answers the rest as OpenSSH does.
func (c *connection) globalRequest(req *ssh.Request) {
	if req.Type == "no-more-sessions@openssh.com" {
		c.noMoreSessions.Store(true)
	}
	// sshd fails keepalive@openssh.com too, and the client takes either answer as the server being alive.
	if err := req.Reply(false, nil); err != nil {
		c.srv.report(fmt.Sprintf("ssh: sandbox %s: answer a %s request: %v", c.opts.Sandbox, req.Type, err))
	}
}

func acquire(slots chan struct{}) bool {
	select {
	case slots <- struct{}{}:
		return true
	default:
		return false
	}
}

// quiet drops the error of a stream another side closed first.
func quiet(err error) error {
	if errors.Is(err, net.ErrClosed) {
		return nil
	}

	return err
}
