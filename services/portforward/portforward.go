// Package portforward listens on the host ports an operator forwarded and carries each connection to its port inside a sandbox.
package portforward

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/splice"
)

// Dial opens one stream to a port on the loopback of a running sandbox; models.Provider.DialPort is one.
type Dial func(ctx context.Context, id string, port uint16) (net.Conn, error)

// dialBudget bounds the reach into the sandbox, which the guest bounds again at 10 s; a refusal comes back at once.
const dialBudget = 15 * time.Second

// acceptBackoff spaces the accepts after one the host refused, as for a full fd table, so the loop does not spin.
const acceptBackoff = 100 * time.Millisecond

// Address is where a forward listens: the loopback, or every interface for a public one.
func Address(public bool) string {
	if public {
		return "0.0.0.0"
	}

	return "127.0.0.1"
}

// Status is what the host does with one host port now.
type Status struct {
	// Sandbox is the one the listener carries to, empty when no listener was ever asked for.
	Sandbox   string
	Listening bool
	// Error is why the port is not listening, or else why the last connection could not reach the sandbox, in words a public route may show.
	Error string
}

// The connection caps a forwarder starts with, per host port and across every forward.
const (
	DefaultMaxConnsPerPort = 512
	DefaultMaxConns        = 4096
)

// Limits bounds what the forwards hold: a zero cap is the default. A zero IdleTimeout closes no idle connection, since a quiet pooled client is healthy.
type Limits struct {
	MaxConnsPerPort int
	MaxConns        int
	IdleTimeout     time.Duration
}

func (l Limits) orDefaults() Limits {
	if l.MaxConnsPerPort == 0 {
		l.MaxConnsPerPort = DefaultMaxConnsPerPort
	}
	if l.MaxConns == 0 {
		l.MaxConns = DefaultMaxConns
	}
	return l
}

// Forwarder owns every forward listener of the daemon.
type Forwarder struct {
	dial   Dial
	report func(string)
	// hidden is the interface a public forward never counts as reachable on: the bridge the sandboxes sit behind.
	hidden string
	limits Limits

	mu    sync.Mutex
	ports map[uint16]*forward
	// clients counts the connections every forward carries or dials for, under mu.
	clients int
}

type forward struct {
	id       string
	spec     models.PortForward
	listener net.Listener
	// reason is why listener is nil, or why the last dial failed while it is up; the daemon log has the cause.
	reason string
	// refusal is the cap the last connection met, kept apart from reason so a dial that finishes later cannot clear it; the next admission does.
	refusal string
	// ctx ends every dial still in flight when the forward goes.
	ctx    context.Context
	cancel context.CancelFunc
	// conns holds both ends of every connection, so a drop frees a guest read that a half close left waiting.
	conns map[net.Conn]struct{}
	// clients counts the client connections this forward carries or dials for.
	clients int
}

// New answers a forwarder with no listener; report takes what a connection broke mid-stream.
func New(dial Dial, report func(string), hidden string, limits Limits) *Forwarder {
	return &Forwarder{dial: dial, report: report, hidden: hidden, limits: limits.orDefaults(), ports: map[uint16]*forward{}}
}

// Open puts up one forward of a running sandbox: a forward it already has changes in place, and one it lacks binds.
func (f *Forwarder) Open(id string, spec models.PortForward) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.open(id, spec)
}

func (f *Forwarder) open(id string, spec models.PortForward) error {
	fw, ok := f.ports[spec.HostPort]
	if ok && fw.id != id {
		if err := f.drop(spec.HostPort); err != nil {
			return err
		}
		ok = false
	}
	if !ok {
		ctx, cancel := context.WithCancel(context.Background())
		fw = &forward{id: id, ctx: ctx, cancel: cancel, conns: map[net.Conn]struct{}{}}
		f.ports[spec.HostPort] = fw
	}

	// A new guest port takes the next connection; one already carried stays where it went.
	rebind := fw.listener == nil || fw.spec.Public != spec.Public
	narrowed := ok && fw.spec.Public && !spec.Public
	fw.spec = spec
	if !rebind {
		return nil
	}

	// The loopback and the wildcard bind of one port conflict, so the old listener goes first.
	if fw.listener != nil {
		err := fw.listener.Close()
		fw.listener = nil
		if err != nil && !errors.Is(err, net.ErrClosed) {
			fw.reason = fmt.Sprintf("the host did not let go of port %d; the daemon log has why", spec.HostPort)

			return fmt.Errorf("close the listener on host port %d: %w", spec.HostPort, err)
		}
	}
	// A forward made private ends what its public listener let in, loopback clients too, since one listener carried both.
	if narrowed {
		f.cut(fw)
	}

	l, err := net.Listen("tcp4", net.JoinHostPort(Address(spec.Public), strconv.Itoa(int(spec.HostPort))))
	if err != nil {
		bind := &BindError{Port: spec.HostPort, Err: err}
		fw.reason = bind.Public()

		return bind
	}
	fw.listener, fw.reason = l, ""
	go f.accept(fw, l)

	return nil
}

// Set makes one sandbox's forwards exactly want; a port the host refuses keeps why in its status and is retried next Set.
func (f *Forwarder) Set(id string, want []models.PortForward) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	wanted := map[uint16]bool{}
	for _, spec := range want {
		wanted[spec.HostPort] = true
	}

	var errs []error
	for port, fw := range f.ports {
		if fw.id == id && !wanted[port] {
			errs = append(errs, f.drop(port))
		}
	}
	for _, spec := range want {
		errs = append(errs, f.openOrNote(id, spec))
	}

	return errors.Join(errs...)
}

// openOrNote opens one forward for Set; a port the host refuses is no error, and its reason reports only when it changes.
func (f *Forwarder) openOrNote(id string, spec models.PortForward) error {
	was := f.reason(spec.HostPort)
	err := f.open(id, spec)
	_, refused := errors.AsType[*BindError](err)
	if refused && f.reason(spec.HostPort) != was {
		f.report(fmt.Sprintf("sandbox %s: %v", id, err))
	}
	if refused || err == nil {
		return nil
	}

	return fmt.Errorf("sandbox %s: %w", id, err)
}

func (f *Forwarder) reason(hostPort uint16) string {
	fw, ok := f.ports[hostPort]
	if !ok {
		return ""
	}

	return fw.reason
}

// Probe binds the address spec asks for and lets it go, so a create refuses a host port the host would not give it before anything is built.
func (f *Forwarder) Probe(spec models.PortForward) error {
	l, err := net.Listen("tcp4", net.JoinHostPort(Address(spec.Public), strconv.Itoa(int(spec.HostPort))))
	if err != nil {
		return &BindError{Port: spec.HostPort, Err: err}
	}
	if err := l.Close(); err != nil {
		return fmt.Errorf("let go of host port %d after a probe: %w", spec.HostPort, err)
	}

	return nil
}

// Close ends the forward on one host port of sandbox id, its listener and every connection it carries; another sandbox's is not touched.
func (f *Forwarder) Close(id string, hostPort uint16) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	fw, ok := f.ports[hostPort]
	if !ok || fw.id != id {
		return nil
	}

	return f.drop(hostPort)
}

// CloseSandbox ends every forward of one sandbox, so a stop or a pause leaves no listener that reaches nothing.
func (f *Forwarder) CloseSandbox(id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	var errs []error
	for port, fw := range f.ports {
		if fw.id == id {
			errs = append(errs, f.drop(port))
		}
	}

	return errors.Join(errs...)
}

// Sandboxes names every sandbox with a forward, a refused one included, so a sync reaches one whose record is gone.
func (f *Forwarder) Sandboxes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	var ids []string
	for _, fw := range f.ports {
		if !slices.Contains(ids, fw.id) {
			ids = append(ids, fw.id)
		}
	}
	slices.Sort(ids)

	return ids
}

// Status says whether hostPort listens and for which sandbox, and why not or what the last connection hit.
func (f *Forwarder) Status(hostPort uint16) Status {
	f.mu.Lock()
	defer f.mu.Unlock()

	fw, ok := f.ports[hostPort]
	if !ok {
		return Status{}
	}

	return Status{Sandbox: fw.id, Listening: fw.listener != nil, Error: cmp.Or(fw.refusal, fw.reason)}
}

// cut closes every connection the forward carries and keeps the forward; a close that fails goes to the report, since the listener change it serves already took.
func (f *Forwarder) cut(fw *forward) {
	for conn := range fw.conns {
		delete(fw.conns, conn)
		if err := quiet(conn.Close()); err != nil {
			f.report(fmt.Sprintf("sandbox %s: close a connection host port %d carried while public: %v", fw.id, fw.spec.HostPort, err))
		}
	}
}

// drop takes the forward off the map whatever its close answers, so a retry finds nothing left to close.
func (f *Forwarder) drop(hostPort uint16) error {
	fw := f.ports[hostPort]
	delete(f.ports, hostPort)
	fw.cancel()

	var errs []error
	if fw.listener != nil {
		errs = append(errs, quiet(fw.listener.Close()))
	}
	for conn := range fw.conns {
		errs = append(errs, quiet(conn.Close()))
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("close the forward on host port %d: %w", hostPort, err)
	}

	return nil
}

func (f *Forwarder) accept(fw *forward, l net.Listener) {
	for {
		conn, err := l.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			f.acceptFailed(fw, err)
			time.Sleep(acceptBackoff)

			continue
		}

		guest, err := f.track(fw, l, conn)
		if errors.Is(err, errEnded) {
			f.reject(fw, conn)

			return
		}
		if err != nil {
			f.refuse(fw, conn, err)

			continue
		}
		go f.serve(fw, conn, guest)
	}
}

func (f *Forwarder) acceptFailed(fw *forward, err error) {
	if f.note(fw, fmt.Sprintf("the host refused a connection to port %d; the daemon log has why", fw.spec.HostPort)) {
		f.report(fmt.Sprintf("sandbox %s: accept on a forwarded host port: %v", fw.id, err))
	}
}

// reject closes a connection that reached a forward after it ended.
func (f *Forwarder) reject(fw *forward, conn net.Conn) {
	if err := quiet(conn.Close()); err != nil {
		f.report(fmt.Sprintf("sandbox %s: close a connection to a forward that ended: %v", fw.id, err))
	}
}

// errEnded is a connection that reached a listener closed meanwhile.
var errEnded = errors.New("the forward ended")

// LimitError is a connection past what one host port, or every forward, carries at once.
type LimitError struct {
	Port  uint16
	Limit int
	// Daemon is a refusal by the cap across every forward, not by the port's own.
	Daemon bool
}

func (e *LimitError) Error() string {
	if e.Daemon {
		return fmt.Sprintf("the daemon's forwards carry %d connections, the most they carry at once (shard daemon --max-forward-conns)", e.Limit)
	}

	return fmt.Sprintf("host port %d carries %d connections, the most one forward carries at once (shard daemon --max-forward-conns-per-port)", e.Port, e.Limit)
}

// track holds conn under its forward and answers the guest port it goes to, unless the listener was closed meanwhile or a cap is full.
func (f *Forwarder) track(fw *forward, l net.Listener, conn net.Conn) (uint16, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if fw.listener != l {
		return 0, errEnded
	}
	if fw.clients >= f.limits.MaxConnsPerPort {
		return 0, &LimitError{Port: fw.spec.HostPort, Limit: f.limits.MaxConnsPerPort}
	}
	if f.clients >= f.limits.MaxConns {
		return 0, &LimitError{Port: fw.spec.HostPort, Limit: f.limits.MaxConns, Daemon: true}
	}
	fw.conns[conn] = struct{}{}
	fw.clients++
	f.clients++
	fw.refusal = ""

	return fw.spec.GuestPort, nil
}

// refuse closes a connection past a cap, and reports the cap once per run of refusals.
func (f *Forwarder) refuse(fw *forward, conn net.Conn, err error) {
	if f.noteRefusal(fw, err.Error()) {
		f.report(fmt.Sprintf("sandbox %s: refuse a connection: %v", fw.id, err))
	}
	if err := quiet(conn.Close()); err != nil {
		f.report(fmt.Sprintf("sandbox %s: close a connection past the cap: %v", fw.id, err))
	}
}

// release frees the slot track took for a client connection.
func (f *Forwarder) release(fw *forward, client net.Conn) {
	f.mu.Lock()
	defer f.mu.Unlock()

	delete(fw.conns, client)
	fw.clients--
	f.clients--
}

// hold tracks the guest end of a connection, unless the forward went or cut the client while its dial was in flight; both run under f.mu.
func (f *Forwarder) hold(fw *forward, client, upstream net.Conn) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	if _, held := fw.conns[client]; fw.ctx.Err() != nil || !held {
		return false
	}
	fw.conns[upstream] = struct{}{}

	return true
}

func (f *Forwarder) untrack(fw *forward, conn net.Conn) {
	f.mu.Lock()
	defer f.mu.Unlock()

	delete(fw.conns, conn)
}

// note keeps reason as the forward's, empty once a connection gets through, and says whether it changed, so a client retrying logs one line.
func (f *Forwarder) note(fw *forward, reason string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	if fw.listener == nil || fw.reason == reason {
		return false
	}
	fw.reason = reason

	return true
}

// noteRefusal keeps the cap a connection met and says whether it changed, so a client retrying past a cap logs one line.
func (f *Forwarder) noteRefusal(fw *forward, refusal string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	if fw.refusal == refusal {
		return false
	}
	fw.refusal = refusal

	return true
}

func (f *Forwarder) serve(fw *forward, client net.Conn, guest uint16) {
	defer f.release(fw, client)

	ctx, cancel := context.WithTimeout(fw.ctx, dialBudget)
	upstream, err := f.dial(ctx, fw.id, guest)
	cancel()
	if err != nil {
		if f.note(fw, unreached(guest, err)) {
			f.report(fmt.Sprintf("sandbox %s: a connection did not reach port %d: %v", fw.id, guest, err))
		}
		if err := quiet(client.Close()); err != nil {
			f.report(fmt.Sprintf("sandbox %s: close a connection the sandbox did not take: %v", fw.id, err))
		}

		return
	}
	// The drop or cut that ended the connection closed the client already.
	if !f.hold(fw, client, upstream) {
		f.reject(fw, upstream)

		return
	}
	defer f.untrack(fw, upstream)
	f.note(fw, "")

	if err := f.carry(client, upstream); err != nil {
		f.report(fmt.Sprintf("sandbox %s: a connection to port %d broke: %v", fw.id, guest, err))
	}
}

// carry splices the two ends, and closes both once neither has carried a byte for the idle timeout.
func (f *Forwarder) carry(client, upstream net.Conn) error {
	if f.limits.IdleTimeout <= 0 {
		return splice.Conns(client, upstream)
	}

	seen := &activity{}
	seen.touch()
	done := make(chan struct{})
	defer close(done)
	go seen.watch(f.limits.IdleTimeout, done, func() {
		// Both close, so each copy ends with an ordinary closed-connection error and splice reports nothing.
		_ = client.Close()
		_ = upstream.Close()
	})

	return splice.Conns(touching(client, seen), touching(upstream, seen))
}

// activity is when either end of one connection last carried a byte, in unix nanoseconds.
type activity struct{ last atomic.Int64 }

func (a *activity) touch() { a.last.Store(time.Now().UnixNano()) }

// watch calls idle once nothing touched a for timeout, unless done closes first.
func (a *activity) watch(timeout time.Duration, done <-chan struct{}, idle func()) {
	ticker := time.NewTicker(max(timeout/4, time.Second))
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
		}
		if time.Since(time.Unix(0, a.last.Load())) >= timeout {
			idle()

			return
		}
	}
}

// touching marks a on every read of conn, and keeps its half close where conn has one.
func touching(conn net.Conn, a *activity) net.Conn {
	if closer, ok := conn.(interface{ CloseWrite() error }); ok {
		return halfClosing{touched: touched{Conn: conn, seen: a}, closeWrite: closer.CloseWrite}
	}

	return touched{Conn: conn, seen: a}
}

type touched struct {
	net.Conn
	seen *activity
}

func (c touched) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.seen.touch()
	}

	return n, err
}

type halfClosing struct {
	touched
	closeWrite func() error
}

func (c halfClosing) CloseWrite() error { return c.closeWrite() }

// unreached says why a dial into the sandbox failed without the host paths and the substrate's text behind it.
func unreached(guest uint16, err error) string {
	if errors.Is(err, syscall.ECONNREFUSED) {
		return fmt.Sprintf("nothing listens on 127.0.0.1:%d in the sandbox", guest)
	}
	if errors.Is(err, models.ErrUnsupported) {
		return "the sandbox runs a shard-init from before port forwards: stop and start it"
	}

	return fmt.Sprintf("the last connection did not reach port %d in the sandbox; the daemon log has why", guest)
}

func quiet(err error) error {
	if errors.Is(err, net.ErrClosed) {
		return nil
	}

	return err
}

// BindError is a host port the host would not listen on: another process holds it, or it is privileged and the daemon is not root.
type BindError struct {
	Port uint16
	Err  error
}

func (e *BindError) Error() string {
	return fmt.Sprintf("listen on host port %d: %v", e.Port, e.Err)
}

func (e *BindError) Unwrap() error { return e.Err }

// Public names the port and what to do, never the host's own wording.
func (e *BindError) Public() string {
	if errors.Is(e.Err, syscall.EADDRINUSE) {
		return fmt.Sprintf("host port %d is in use on the host: pick another host port", e.Port)
	}
	if errors.Is(e.Err, syscall.EACCES) {
		return fmt.Sprintf("host port %d is privileged and the daemon does not run as root: pick a host port of 1024 or more", e.Port)
	}

	return fmt.Sprintf("the host did not listen on port %d; the daemon log has why", e.Port)
}
