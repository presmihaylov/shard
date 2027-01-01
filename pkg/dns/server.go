// Package dns is the resolver on the bridge gateway: it judges every question by name through a director
// before any upstream is asked, so a name the director refuses is never resolved and never carries a query out.
package dns

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/presmihaylov/shard/pkg/lograte"
)

const (
	// Port is where the resolver listens on the gateway, over udp and tcp alike.
	Port = 53

	// maxMessage is the largest DNS message, which is what a tcp frame or an EDNS answer can carry.
	maxMessage = 65535
	// maxInflight bounds the handlers at once, so a query storm cannot hold a goroutine and a buffer per packet.
	maxInflight = 256
	// maxPerSource bounds one sandbox's share of them, so no single guest can fill the pool for its siblings.
	maxPerSource = 16
	// maxTCPConns bounds the tcp connections held at once over every source, counted from accept, before any question arrives.
	maxTCPConns = 512

	// upstreamTimeout is each upstream's budget alone, so the two the daemon names both fit in the 5 s a guest's stub waits.
	upstreamTimeout = 2 * time.Second
	idleTimeout     = 5 * time.Second

	// refusedTTL is short, so a name the policy opens later resolves for real soon after.
	refusedTTL = 5
)

// Refused is the address a refused name gets, so the guest connects and the proxy says why; RFC 5737 keeps it off every real network.
var Refused = netip.AddrFrom4([4]byte{192, 0, 2, 1})

// localSuffixes never name a public host, so a refused name under one stays NXDOMAIN, which is what a client probing for a local service expects.
var localSuffixes = []string{".alt", ".arpa", ".internal", ".invalid", ".local", ".localhost", ".onion", ".test"}

// Question is one name a sandbox asked for, and the address it asked from.
type Question struct {
	Source netip.Addr
	// Name is lowercase and without the trailing dot, the way the proxy names a host.
	Name string
}

// Director says whether a question may be resolved; the resolver itself knows no policy.
type Director interface {
	Resolve(ctx context.Context, q Question) (Ruling, error)
}

// Ruling is a Director's answer to one question.
type Ruling struct {
	Allowed bool
	// Explained says the proxy refuses a request to the name without a lookup of its own, so a refused question may lead the guest there.
	Explained bool
	// Asker is who the Director judged the question for, which the Observer is told so an address that changes hands mid-lookup is caught.
	Asker string
	// Upstream answers an allowed question in place of the configured ones, with no fallback to them; nil asks those.
	Upstream Upstream
}

// Upstream answers one DNS message, over udp or tcp as the guest asked.
type Upstream interface {
	Exchange(ctx context.Context, proto string, msg []byte) ([]byte, error)
}

// Dial opens the connection one question goes out on.
type Dial func(ctx context.Context, proto, address string) (net.Conn, error)

// Answer is one IPv4 address an upstream answered a question with, and how long the answer holds.
type Answer struct {
	Addr netip.Addr
	TTL  time.Duration
}

// Observer hears the addresses of each answer before the guest does, so whatever keys on them is ready when the guest connects.
type Observer interface {
	Answered(ctx context.Context, ruling Ruling, q Question, answers []Answer) error
}

// Config is what a Server is built from.
type Config struct {
	// Address is the gateway address both listeners bind; the host drops a sandbox source that arrives off the bridge, so a question's source is who sent it.
	Address netip.Addr
	// Upstreams are asked in turn for an allowed question, and the first that answers wins.
	Upstreams []netip.AddrPort
	Director  Director
	// Observer is told every answered question's addresses; nil tells no one.
	Observer Observer
	Log      *log.Logger
}

// Server answers udp and tcp questions from sandboxes with what the director allows.
type Server struct {
	cfg Config
	// log bounds each source's fault lines, since a guest can send a packet that does not parse as fast as its link runs (SHARD-347).
	log      *lograte.Log
	inflight chan struct{}
	tcpConns chan struct{}
	timeout  time.Duration

	mu sync.Mutex
	// sources counts the udp handlers and tcp connections each source holds now.
	sources map[netip.Addr]int
}

func New(cfg Config) (*Server, error) {
	if cfg.Director == nil || cfg.Log == nil {
		return nil, errors.New("the resolver needs a director and a log")
	}
	if !cfg.Address.IsValid() {
		return nil, errors.New("the resolver needs an address to listen on")
	}
	if len(cfg.Upstreams) == 0 {
		return nil, errors.New("the resolver needs an upstream to forward to")
	}

	return &Server{cfg: cfg, log: lograte.New(cfg.Log, "dns"), inflight: make(chan struct{}, maxInflight), tcpConns: make(chan struct{}, maxTCPConns), timeout: upstreamTimeout, sources: map[netip.Addr]int{}}, nil
}

// Run listens on the port at the address, over udp and tcp, and serves until ctx ends.
func (s *Server) Run(ctx context.Context) error {
	address := netip.AddrPortFrom(s.cfg.Address, Port).String()

	udp, err := net.ListenPacket("udp", address)
	if err != nil {
		return fmt.Errorf("listen for udp questions: %w", err)
	}

	tcp, err := net.Listen("tcp", address)
	if err != nil {
		return errors.Join(fmt.Errorf("listen for tcp questions: %w", err), udp.Close())
	}

	return s.Serve(ctx, udp, tcp)
}

// Serve runs the resolver over two listeners it then owns, so a test can hand it loopback ports.
func (s *Server) Serve(ctx context.Context, udp net.PacketConn, tcp net.Listener) error {
	errs := make(chan error, 2)

	var wg sync.WaitGroup
	wg.Go(func() { errs <- s.serveUDP(ctx, &wg, udp) })
	wg.Go(func() { errs <- s.serveTCP(ctx, &wg, tcp) })

	var err error
	select {
	case <-ctx.Done():
	case err = <-errs:
	}

	// Closing both ends the other loop, and the handlers in flight end with the context they were given.
	closeErr := errors.Join(udp.Close(), tcp.Close())
	wg.Wait()

	return errors.Join(err, closeErr)
}

func (s *Server) serveUDP(ctx context.Context, wg *sync.WaitGroup, conn net.PacketConn) error {
	buf := make([]byte, maxMessage)
	for {
		n, from, err := conn.ReadFrom(buf)
		if errors.Is(err, net.ErrClosed) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read a udp question: %w", err)
		}

		msg := make([]byte, n)
		copy(msg, buf[:n])

		source, err := sourceOf(from)
		if err != nil {
			s.log.Printf(netip.Addr{}, "dns: %v", err)

			continue
		}
		// A question past the source's bound is dropped, not refused: the stub asks again, and a reply would be one more write per flood packet.
		if !s.admit(source) {
			continue
		}

		if !s.spawn(ctx, wg, func() {
			defer s.leave(source)

			answer, err := s.answer(ctx, source, msg, "udp")
			if err != nil {
				s.log.Printf(source, "dns: %s: %v", from, err)
			}
			if answer == nil {
				return
			}
			// The asker is the only one who could hear a write failure, so the log is where it goes.
			if _, err := conn.WriteTo(answer, from); err != nil {
				s.log.Printf(source, "dns: %s: write the answer: %v", from, err)
			}
		}) {
			s.leave(source)

			return nil
		}
	}
}

func (s *Server) serveTCP(ctx context.Context, wg *sync.WaitGroup, ln net.Listener) error {
	for {
		conn, err := ln.Accept()
		if errors.Is(err, net.ErrClosed) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("accept a tcp question: %w", err)
		}

		source, err := sourceOf(conn.RemoteAddr())
		if err != nil {
			s.log.Printf(netip.Addr{}, "dns: %v", err)
			s.close(source, conn)

			continue
		}
		// A connection past the source's bound, or past every source's, is closed at accept, so many sources cannot spend the daemon's descriptors.
		if !s.admit(source) {
			s.close(source, conn)

			continue
		}
		select {
		case s.tcpConns <- struct{}{}:
		default:
			s.leave(source)
			s.close(source, conn)

			continue
		}

		wg.Go(func() {
			defer func() { <-s.tcpConns }()
			defer s.leave(source)
			s.serveConn(ctx, source, conn)
		})
	}
}

// spawn runs one handler under the in-flight bound, and says no once the context is done.
func (s *Server) spawn(ctx context.Context, wg *sync.WaitGroup, handle func()) bool {
	if !s.hold(ctx) {
		return false
	}

	wg.Go(func() {
		defer s.free()
		handle()
	})

	return true
}

// hold takes one in-flight slot, and says no once the context is done rather than wait on a full pool.
func (s *Server) hold(ctx context.Context) bool {
	select {
	case s.inflight <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (s *Server) free() {
	<-s.inflight
}

// admit counts one more handler for a source, and says no at the bound so one guest never fills the pool for its siblings.
func (s *Server) admit(source netip.Addr) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.sources[source] >= maxPerSource {
		return false
	}
	s.sources[source]++

	return true
}

func (s *Server) leave(source netip.Addr) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.sources[source]--
	if s.sources[source] == 0 {
		delete(s.sources, source)
	}
}

func (s *Server) close(source netip.Addr, conn net.Conn) {
	if err := conn.Close(); err != nil {
		s.log.Printf(source, "dns: %s: close: %v", conn.RemoteAddr(), err)
	}
}

// serveConn answers every framed question on one tcp connection until the guest hangs up or goes quiet.
func (s *Server) serveConn(ctx context.Context, source netip.Addr, conn net.Conn) {
	defer s.close(source, conn)

	for {
		if err := conn.SetDeadline(time.Now().Add(idleTimeout)); err != nil {
			s.log.Printf(source, "dns: %s: %v", conn.RemoteAddr(), err)

			return
		}

		msg, err := readFramed(conn)
		// A hang-up and a quiet connection are how a tcp exchange ends, not faults.
		if errors.Is(err, io.EOF) || errors.Is(err, os.ErrDeadlineExceeded) {
			return
		}
		if err != nil {
			s.log.Printf(source, "dns: %s: read a tcp question: %v", conn.RemoteAddr(), err)

			return
		}

		// The slot is held for one answer and not for the connection, so an idle connection keeps no sibling's question waiting.
		if !s.hold(ctx) {
			return
		}
		answer, err := s.answer(ctx, source, msg, "tcp")
		s.free()
		if err != nil {
			s.log.Printf(source, "dns: %s: %v", conn.RemoteAddr(), err)
		}
		if answer == nil {
			continue
		}

		if _, err := conn.Write(framed(answer)); err != nil {
			s.log.Printf(source, "dns: %s: write the answer: %v", conn.RemoteAddr(), err)

			return
		}
	}
}

// answer judges one message: the reply to send, nil when it gets none, and the fault to log, which never names the question.
func (s *Server) answer(ctx context.Context, source netip.Addr, msg []byte, proto string) ([]byte, error) {
	var p dnsmessage.Parser

	header, err := p.Start(msg)
	if err != nil {
		return nil, fmt.Errorf("parse a question: %w", err)
	}
	// An answer sent to a server is not a question, and answering it would make a loop of two servers.
	if header.Response {
		return nil, nil
	}
	if header.OpCode != 0 {
		return reply(header, nil, dnsmessage.RCodeNotImplemented)
	}

	q, err := p.Question()
	if err != nil {
		return reply(header, nil, dnsmessage.RCodeFormatError)
	}
	// One question per message is what every resolver sends, and a second one has no name to judge by.
	if _, err := p.Question(); !errors.Is(err, dnsmessage.ErrSectionDone) {
		return reply(header, &q, dnsmessage.RCodeFormatError)
	}

	question := Question{Source: source, Name: canonical(q.Name.String())}
	ruling, err := s.cfg.Director.Resolve(ctx, question)
	if err != nil {
		return servfail(header, &q, fmt.Errorf("judge a question: %w", err))
	}
	if !ruling.Allowed {
		return refuse(header, q, question.Name, ruling.Explained)
	}

	answer, err := s.forward(ctx, ruling.Upstream, proto, msg)
	if err != nil {
		return servfail(header, &q, fmt.Errorf("forward a question: %w", err))
	}
	if s.cfg.Observer == nil {
		return answer, nil
	}

	// An answer the observer cannot keep fails, so the guest never holds an address its rules cannot match yet.
	addrs, err := addresses(answer, q.Name)
	if err != nil {
		return servfail(header, &q, fmt.Errorf("read the answer's addresses: %w", err))
	}
	if err := s.cfg.Observer.Answered(ctx, ruling, question, addrs); err != nil {
		return servfail(header, &q, fmt.Errorf("keep the answer: %w", err))
	}

	return answer, nil
}

// maxChain bounds the CNAMEs followed from the question, as a resolver bounds its own chase.
const maxChain = 16

// addresses is the A records an answer holds for the name asked, followed through its CNAMEs.
func addresses(answer []byte, name dnsmessage.Name) ([]Answer, error) {
	var p dnsmessage.Parser
	header, err := p.Start(answer)
	if err != nil {
		return nil, err
	}
	if header.RCode != dnsmessage.RCodeSuccess {
		return nil, nil
	}
	if err := p.SkipAllQuestions(); err != nil {
		return nil, err
	}
	resources, err := p.AllAnswers()
	if err != nil {
		return nil, err
	}

	// An owner maps to the shortest TTL on its path from the question, since the guest's cache drops the address when any link expires.
	owners := map[string]uint32{canonical(name.String()): math.MaxUint32}
	for range maxChain {
		grew := false
		for _, r := range resources {
			cname, ok := r.Body.(*dnsmessage.CNAMEResource)
			if !ok || r.Header.Class != dnsmessage.ClassINET {
				continue
			}
			path, found := owners[canonical(r.Header.Name.String())]
			if !found {
				continue
			}
			target := canonical(cname.CNAME.String())
			ttl := min(path, r.Header.TTL)
			if held, found := owners[target]; found && held <= ttl {
				continue
			}
			owners[target] = ttl
			grew = true
		}
		if !grew {
			break
		}
	}

	var out []Answer
	for _, r := range resources {
		a, ok := r.Body.(*dnsmessage.AResource)
		if !ok || r.Header.Class != dnsmessage.ClassINET {
			continue
		}
		path, found := owners[canonical(r.Header.Name.String())]
		if !found {
			continue
		}
		out = append(out, Answer{Addr: netip.AddrFrom4(a.A), TTL: time.Duration(min(path, r.Header.TTL)) * time.Second})
	}

	return out, nil
}

// servfail pairs a fault with the reply that admits it, so the caller logs one and sends the other.
func servfail(header dnsmessage.Header, q *dnsmessage.Question, fault error) ([]byte, error) {
	out, err := reply(header, q, dnsmessage.RCodeServerFailure)

	return out, errors.Join(fault, err)
}

// forward sends the question to the ruling's own upstream, or to the configured ones, over the protocol it came in on.
func (s *Server) forward(ctx context.Context, upstream Upstream, proto string, msg []byte) ([]byte, error) {
	if upstream != nil {
		return upstream.Exchange(ctx, proto, msg)
	}

	return exchangeFirst(ctx, (&net.Dialer{}).DialContext, s.cfg.Upstreams, proto, msg, s.timeout)
}

// Exchange asks the upstreams in turn over dial, and answers with the first answer to the question.
func Exchange(ctx context.Context, dial Dial, upstreams []netip.AddrPort, proto string, msg []byte) ([]byte, error) {
	return exchangeFirst(ctx, dial, upstreams, proto, msg, upstreamTimeout)
}

func exchangeFirst(ctx context.Context, dial Dial, upstreams []netip.AddrPort, proto string, msg []byte, timeout time.Duration) ([]byte, error) {
	var errs []error
	for _, upstream := range upstreams {
		answer, err := exchange(ctx, dial, proto, upstream, msg, timeout)
		if err == nil {
			err = answers(answer, msg)
		}
		if err == nil {
			return answer, nil
		}
		errs = append(errs, fmt.Errorf("%s: %w", upstream, err))
	}

	return nil, fmt.Errorf("no upstream answered: %w", errors.Join(errs...))
}

// answers says whether a message is the answer to the question sent.
func answers(answer, question []byte) error {
	var p dnsmessage.Parser
	header, err := p.Start(answer)
	if err != nil {
		return fmt.Errorf("parse the answer: %w", err)
	}
	if !header.Response || !slices.Equal(answer[:2], question[:2]) {
		return errors.New("the answer is not to the question sent")
	}

	return nil
}

// exchange sends one message and reads one answer over a connection of its own, so answers never cross.
func exchange(ctx context.Context, dial Dial, proto string, upstream netip.AddrPort, msg []byte, timeout time.Duration) (answer []byte, err error) {
	// A packet this upstream drops spends its own budget, never the next upstream's (SHARD-785).
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	conn, err := dial(ctx, proto, upstream.String())
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, conn.Close()) }()

	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return nil, err
		}
	}

	if proto == "tcp" {
		if _, err := conn.Write(framed(msg)); err != nil {
			return nil, err
		}

		return readFramed(conn)
	}

	if _, err := conn.Write(msg); err != nil {
		return nil, err
	}

	buf := make([]byte, maxMessage)
	n, err := conn.Read(buf)
	if err != nil {
		return nil, err
	}

	return buf[:n], nil
}

// refuse answers a refused name without an upstream: Refused for an A question the proxy explains, and no records for any other type, as NXDOMAIN there would end the lookup of the whole name.
func refuse(header dnsmessage.Header, q dnsmessage.Question, name string, explained bool) ([]byte, error) {
	if !explained || local(name) {
		return reply(header, &q, dnsmessage.RCodeNameError)
	}
	if q.Type != dnsmessage.TypeA || q.Class != dnsmessage.ClassINET {
		return reply(header, &q, dnsmessage.RCodeSuccess)
	}

	return reply(header, &q, dnsmessage.RCodeSuccess, Refused)
}

// local says a name is a single label or under a suffix no public host has.
func local(name string) bool {
	return !strings.Contains(name, ".") || slices.ContainsFunc(localSuffixes, func(suffix string) bool { return strings.HasSuffix(name, suffix) })
}

// reply answers without an upstream: the header and question echoed, since a stub refuses an answer that echoes nothing, the code that says why, and an A record per address.
func reply(header dnsmessage.Header, q *dnsmessage.Question, rcode dnsmessage.RCode, addrs ...netip.Addr) ([]byte, error) {
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{
		ID:                 header.ID,
		Response:           true,
		OpCode:             header.OpCode,
		RecursionDesired:   header.RecursionDesired,
		RecursionAvailable: true,
		RCode:              rcode,
	})

	if err := b.StartQuestions(); err != nil {
		return nil, fmt.Errorf("build the reply: %w", err)
	}
	if q != nil {
		if err := b.Question(*q); err != nil {
			return nil, fmt.Errorf("build the reply: %w", err)
		}
	}
	if err := b.StartAnswers(); err != nil {
		return nil, fmt.Errorf("build the reply: %w", err)
	}
	for _, addr := range addrs {
		if err := b.AResource(dnsmessage.ResourceHeader{Name: q.Name, Class: q.Class, TTL: refusedTTL}, dnsmessage.AResource{A: addr.As4()}); err != nil {
			return nil, fmt.Errorf("build the reply: %w", err)
		}
	}

	out, err := b.Finish()
	if err != nil {
		return nil, fmt.Errorf("build the reply: %w", err)
	}

	return out, nil
}

// framed is the message behind the two-byte length tcp carries it under.
func framed(msg []byte) []byte {
	out := make([]byte, 2+len(msg))
	binary.BigEndian.PutUint16(out, uint16(len(msg))) //nolint:gosec // a DNS message never exceeds maxMessage
	copy(out[2:], msg)

	return out
}

func readFramed(r io.Reader) ([]byte, error) {
	var length [2]byte
	if _, err := io.ReadFull(r, length[:]); err != nil {
		return nil, err
	}

	msg := make([]byte, binary.BigEndian.Uint16(length[:]))
	if _, err := io.ReadFull(r, msg); err != nil {
		return nil, err
	}

	return msg, nil
}

func sourceOf(from net.Addr) (netip.Addr, error) {
	source, err := netip.ParseAddrPort(from.String())
	if err != nil {
		return netip.Addr{}, fmt.Errorf("the question came from %q, which is not an address", from)
	}

	return source.Addr().Unmap(), nil
}

func canonical(name string) string {
	return strings.TrimSuffix(strings.ToLower(name), ".")
}
