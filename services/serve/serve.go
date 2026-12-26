// Package serve is the TCP front of the daemon: it speaks plain HTTP behind a proxy that terminates TLS,
// verifies the JWT each request carries and then splices it onto the daemon's unix socket, byte for byte.
package serve

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/presmihaylov/shard/pkg/lograte"
	"github.com/presmihaylov/shard/services/api"
)

// DefaultListen is loopback, so only a proxy on the same host reaches the plain HTTP front.
const DefaultListen = "127.0.0.1:7850"

const (
	// headBytes bounds the request head the front reads before it decides, so no client grows one forever.
	headBytes = 64 * 1024
	// defaultHeadTimeout bounds a client that connects and then sends nothing.
	defaultHeadTimeout = 10 * time.Second
	// acceptBackoffMin and acceptBackoffMax bound the wait after an Accept that ran out of a resource, as net/http's do.
	acceptBackoffMin = 5 * time.Millisecond
	acceptBackoffMax = time.Second
	// lingerFor bounds the drain before a close, as net/http's rstAvoidanceDelay does.
	lingerFor = 500 * time.Millisecond
)

// unauthorized is the whole answer to a request with no valid token: the socket is never dialed for it.
const unauthorized = `{"error":{"code":"unauthorized","message":"the bearer token is missing or invalid; send a valid token in Authorization: Bearer TOKEN"}}`

// unrouted is the answer to a route no scope reaches, an unknown one or a local one: the socket is never dialed for it.
const unrouted = `{"error":{"code":"forbidden","message":"no token scope reaches this route over the network; check the method and the path"}}`

// forbidden is the answer to a valid token whose scopes do not reach need: the socket is never dialed for it.
func forbidden(need api.Scope) string {
	return fmt.Sprintf(`{"error":{"code":"forbidden","message":"the token lacks %s; use a token with %s"}}`, need, need)
}

// badRequestLine is the answer to a request line net/http would not parse, so the front never checks a route the daemon reads otherwise.
const badRequestLine = `{"error":{"code":"invalid_request","message":"the request line does not parse"}}`

// noProxyHeader is the answer to a trusted proxy's connection that opens with anything but a PROXY header, such as a direct request from that address.
const noProxyHeader = `{"error":{"code":"invalid_request","message":"this address is a trusted proxy, so its connection must open with a PROXY protocol header"}}`

// Config is the wiring one front needs.
type Config struct {
	// Listen defaults to DefaultListen when empty.
	Listen string
	// SigningKeyFile holds the HS256 key that signs and checks every token; empty means <Root>/auth/signing-key, created on first use. Its value is never logged.
	SigningKeyFile string
	// Root is the daemon's state root, which is where the socket the front fronts sits.
	Root string
	// TrustedProxies are the addresses and CIDR prefixes of proxies whose every connection opens with a PROXY protocol header naming the client; empty trusts none.
	TrustedProxies []string
	Out            io.Writer
	// MaxConnections and MaxConnectionsPerToken bound the authorized connections held at once; zero is the default.
	MaxConnections         int
	MaxConnectionsPerToken int
}

// Server is one front, over one signing key and one daemon socket.
type Server struct {
	listen     string
	socket     string
	signingKey []byte
	tokens     *ledger
	caps       *capMux
	trusted    []netip.Prefix
	preAuth    *preAuth
	postAuth   *postAuth
	watch      *watcher
	// sandboxAuth and sandboxWatch do for sandbox tokens what postAuth and watch do for ledger tokens.
	sandboxAuth  *postAuth
	sandboxWatch *watcher
	// answerTimeout is daemonAnswerTimeout outside a test.
	answerTimeout time.Duration
	headTimeout   time.Duration
	log           *log.Logger
	// refusals bounds the lines a flood past the pre-auth cap, or past the authorized caps, writes, per source.
	refusals *lograte.Log
}

// New loads the signing key and the ledger, so every reason to refuse is known before anything binds.
func New(cfg Config) (*Server, error) {
	if cfg.Root == "" {
		return nil, errors.New("shard serve needs a root: the daemon socket it fronts sits under it")
	}

	signingKey, keyPath, err := SigningKey(cfg.Root, cfg.SigningKeyFile)
	if err != nil {
		return nil, err
	}

	tokens, err := newLedger(TokensPath(keyPath))
	if err != nil {
		return nil, err
	}

	caps, err := newCapMux()
	if err != nil {
		return nil, err
	}

	trusted, err := parseTrustedProxies(cfg.TrustedProxies)
	if err != nil {
		return nil, err
	}

	listen := cfg.Listen
	if listen == "" {
		listen = DefaultListen
	}

	out := cfg.Out
	if out == nil {
		out = io.Discard
	}

	total, err := preAuthTotal()
	if err != nil {
		return nil, err
	}

	remote, local := preAuthPools(total)
	connections, perToken, err := connectionCaps(cfg)
	if err != nil {
		return nil, err
	}

	logger := log.New(out, "", log.LstdFlags)

	sandboxFDs := total / sandboxFDShare
	server := &Server{
		listen:        listen,
		socket:        filepath.Join(cfg.Root, api.SocketFile),
		answerTimeout: daemonAnswerTimeout,
		signingKey:    signingKey,
		tokens:        tokens,
		caps:          caps,
		trusted:       trusted,
		preAuth:       newPreAuth(remote, local, preAuthPerSource),
		postAuth:      newPostAuth(connections, perToken, total-sandboxFDs),
		sandboxAuth:   newPostAuth(sandboxConnections, sandboxConnectionsPerToken, sandboxFDs),
		watch:         newWatcher(tokens),
		headTimeout:   defaultHeadTimeout,
		log:           logger,
		refusals:      lograte.New(logger, "serve"),
	}
	server.sandboxWatch = &watcher{interval: tokenCheckInterval, honoured: server.liveSandboxTokens, guards: map[*guarded]struct{}{}}

	return server, nil
}

// connectionCaps reads the two caps on authorized connections, where zero is the default and a negative one is refused.
func connectionCaps(cfg Config) (int, int, error) {
	if cfg.MaxConnections < 0 || cfg.MaxConnectionsPerToken < 0 {
		return 0, 0, fmt.Errorf("the caps on connections must be positive, got %d in total and %d per token", cfg.MaxConnections, cfg.MaxConnectionsPerToken)
	}
	connections, perToken := cfg.MaxConnections, cfg.MaxConnectionsPerToken
	if connections == 0 {
		connections = DefaultConnections
	}
	if perToken == 0 {
		perToken = DefaultConnectionsPerToken
	}

	return connections, perToken, nil
}

// Run binds the front and serves it until ctx ends.
func Run(ctx context.Context, cfg Config) error {
	server, err := New(cfg)
	if err != nil {
		return err
	}

	listener, err := server.Listen()
	if err != nil {
		return err
	}

	server.log.Printf("serve listening on %s over plain http, in front of %s, holding %d authorized connections, %d per token", listener.Addr(), server.socket, server.postAuth.total, server.postAuth.perToken)
	if !loopback(listener.Addr()) {
		server.log.Printf("serve: %s is not loopback, so a token crosses the network in clear text up to this port", listener.Addr())
	}
	if len(server.trusted) > 0 {
		server.log.Printf("serve: a connection from %s must open with a PROXY protocol header, and counts as the client it names", strings.Join(cfg.TrustedProxies, ", "))
	}

	if runtime.GOOS == "darwin" {
		go capLog(ctx, cfg.Out, macServeLog, logCap, logCapEvery, server.log)
	}

	return server.Serve(ctx, listener)
}

// Listen binds the TCP address. TLS is the job of the proxy in front.
func (s *Server) Listen() (net.Listener, error) {
	listener, err := net.Listen("tcp", s.listen)
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", s.listen, err)
	}

	return listener, nil
}

// loopback reports whether addr is reachable from this host alone.
func loopback(addr net.Addr) bool {
	tcp, ok := addr.(*net.TCPAddr)

	return ok && tcp.IP.IsLoopback()
}

// Serve answers until ctx ends; any other end is the listener dying, an error so the unit restarts it.
func (s *Server) Serve(ctx context.Context, listener net.Listener) error {
	accepting := make(chan struct{})
	closed := make(chan error, 1)
	go func() {
		select {
		case <-ctx.Done():
			closed <- listener.Close()
		case <-accepting:
			closed <- nil
		}
	}()

	err := s.accept(ctx, listener)
	close(accepting)

	if ctx.Err() == nil {
		return err
	}

	if err := <-closed; err != nil {
		return fmt.Errorf("close the front on %s: %w", s.listen, err)
	}

	return nil
}

// accept takes connections until the listener dies, and answers each within the pre-auth cap on its own goroutine.
func (s *Server) accept(ctx context.Context, listener net.Listener) error {
	var live sync.WaitGroup
	defer live.Wait()

	var backoff time.Duration
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if !exhausted(err) {
				return fmt.Errorf("accept on %s: %w", listener.Addr(), err)
			}
			backoff = s.waitOut(ctx, err, backoff)

			continue
		}
		backoff = 0

		peer := sourceOf(conn.RemoteAddr())
		held, ok := s.admit(peer)
		if !ok {
			s.refusals.Printf(peer, "refused a connection from %s: it is past the cap on connections that show no token yet, %s", peer, s.preAuth.limits(peer))
			if err := conn.Close(); !quiet(err) {
				s.log.Printf("close the connection from %s past the cap: %v", peer, err)
			}

			continue
		}

		live.Go(func() { s.handle(ctx, conn, held) })
	}
}

// admit takes the pre-auth slot of a connection from peer. A trusted proxy's counts as a remote client until its header names one.
func (s *Server) admit(peer netip.Addr) (*slot, bool) {
	if s.trusts(peer) {
		return s.preAuth.enterPending()
	}

	return s.preAuth.enter(peer)
}

// exhausted reports an Accept error that a connection closing elsewhere cures, which net/http waits out rather than dies on.
func exhausted(err error) bool {
	return errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE) || errors.Is(err, syscall.ENOBUFS) || errors.Is(err, syscall.ENOMEM)
}

// waitOut sleeps the next step of the backoff after an Accept that ran out of a resource, and answers that step.
func (s *Server) waitOut(ctx context.Context, err error, last time.Duration) time.Duration {
	next := min(max(2*last, acceptBackoffMin), acceptBackoffMax)
	s.log.Printf("%v; accepting again in %s", err, next)

	select {
	case <-ctx.Done():
	case <-time.After(next):
	}

	return next
}

// handle checks the token, then stops reading: the rest is bytes both ways. held is the pre-auth slot.
func (s *Server) handle(ctx context.Context, conn net.Conn, held *slot) {
	defer held.free()

	closeConn := func() {
		if err := conn.Close(); !quiet(err) {
			s.log.Printf("close the connection from %s: %v", conn.RemoteAddr(), err)
		}
	}
	defer closeConn()

	// A front that is ending must not wait for a client that holds an idle connection open.
	defer context.AfterFunc(ctx, closeConn)()

	client, head, ok := s.readRequest(conn, held)
	if !ok {
		return
	}

	method, target, ok := requestLine(head)
	if !ok {
		s.reject(client)

		return
	}

	token, err := s.authorize(ctx, head, method, target)
	// A sandbox token brings the daemon connection that admitted it, refused by its scopes or not.
	if token.upstream != nil {
		defer s.closeUpstream(token.upstream, client)
	}
	if err != nil {
		s.deny(client, token.Subject, err)

		return
	}
	// Taken before the pre-auth slot goes, so no connection is ever outside both caps.
	auth, holder := s.capOf(token)
	if limited := auth.enter(holder); limited != nil {
		s.limit(client, token.Subject, limited)

		return
	}
	defer auth.leave(holder)
	s.log.Printf("authorized %s as %s", client.RemoteAddr(), token.Subject)
	head = stampScopes(head, token.Scopes, s.stamps(token)...)
	ctx, stopGuard := s.guard(ctx, token.claims)
	defer stopGuard()
	if token.sandboxToken != "" {
		var stopSandboxGuard func()
		ctx, stopSandboxGuard = s.sandboxWatch.guard(ctx, token.sandboxToken)
		defer stopSandboxGuard()
	}
	defer context.AfterFunc(ctx, closeConn)()
	// A logs -f or an exec attach holds its connection for long, so the post-auth cap, sized for that, bounds it from here.
	held.free()

	upstream := token.upstream
	if upstream == nil {
		upstream, err = s.dialDaemon(ctx, time.Time{})
		if err != nil {
			s.deny(client, token.Subject, err)

			return
		}
		defer s.closeUpstream(upstream, client)
	}
	defer context.AfterFunc(ctx, func() { s.closeUpstream(upstream, client) })()

	if err := errors.Join(s.proxy(client, upstream, head), context.Cause(ctx)); err != nil {
		s.log.Printf("proxy the connection from %s: %v", client.RemoteAddr(), err)
	}
}

func (s *Server) closeUpstream(upstream, client net.Conn) {
	if err := upstream.Close(); !quiet(err) {
		s.log.Printf("close the daemon socket for %s: %v", client.RemoteAddr(), err)
	}
}

// capOf is the cap a token's connections count against, and the id they count under.
func (s *Server) capOf(token grant) (*postAuth, string) {
	if token.sandboxToken != "" {
		return s.sandboxAuth, token.sandboxToken
	}

	return s.postAuth, token.ID
}

// readRequest reads a trusted proxy's PROXY header, then the request head, under one deadline so splitting them buys no time.
// It answers the connection as the client the header named, and moves the pre-auth slot onto that client.
func (s *Server) readRequest(conn net.Conn, held *slot) (net.Conn, []byte, bool) {
	if err := conn.SetReadDeadline(time.Now().Add(s.headTimeout)); err != nil {
		s.log.Printf("set the deadline of the request head from %s: %v", conn.RemoteAddr(), err)

		return nil, nil, false
	}

	client := conn
	if held.pending {
		named, ok := s.unproxy(conn, held)
		if !ok {
			return nil, nil, false
		}
		client = named
	}

	head, err := readHead(client)
	if err != nil {
		s.log.Printf("read the request from %s: %v", client.RemoteAddr(), err)

		return nil, nil, false
	}

	if err := client.SetReadDeadline(time.Time{}); err != nil {
		s.log.Printf("clear the deadline of the request head from %s: %v", client.RemoteAddr(), err)

		return nil, nil, false
	}

	return client, head, true
}

// unproxy reads the PROXY header of a trusted proxy's connection and settles its slot on the client the header names.
// A LOCAL or UNKNOWN header is the proxy's own connection, which counts as the proxy.
func (s *Server) unproxy(conn net.Conn, held *slot) (net.Conn, bool) {
	named, ok, err := readProxyHeader(conn)
	if errors.Is(err, errProxyHeader) {
		s.log.Printf("rejected the connection from %s: %v", conn.RemoteAddr(), err)
		s.answer(conn, "400 Bad Request", noProxyHeader)

		return nil, false
	}
	if err != nil {
		s.log.Printf("read the PROXY header from %s: %v", conn.RemoteAddr(), err)

		return nil, false
	}

	client, source := conn, sourceOf(conn.RemoteAddr())
	if ok {
		client, source = proxied{Conn: conn, client: net.TCPAddrFromAddrPort(named)}, named.Addr()
	}

	if !held.settle(source) {
		s.refusals.Printf(source, "refused a connection from %s through %s: it is past the cap on connections that show no token yet, %s", source, conn.RemoteAddr(), s.preAuth.limits(source))

		return nil, false
	}

	return client, true
}

// readHead reads a byte at a time because a buffered reader would swallow body bytes past the blank line, which the splice would then lose.
func readHead(r io.Reader) ([]byte, error) {
	head := make([]byte, 0, 1024)
	one := make([]byte, 1)

	for {
		n, err := r.Read(one)
		if n > 0 {
			// A bare LF ends the head for the daemon but not for this scan, so it hides a smuggled request the scope check never sees; refuse it.
			if one[0] == '\n' && !bytes.HasSuffix(head, []byte("\r")) {
				return nil, errors.New("the request head has a line feed with no carriage return")
			}
			head = append(head, one[0])
			if bytes.HasSuffix(head, []byte("\r\n\r\n")) {
				return head, nil
			}
			if len(head) >= headBytes {
				return nil, fmt.Errorf("the request head is longer than %d bytes", headBytes)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("read the request head: %w", err)
		}
	}
}

// grant is the token a request got past the front with.
type grant struct {
	// claims of a sandbox token are its own scopes and expiry, under the id of the ledger token that made it.
	claims
	// sandboxToken is the id of the sandbox token, empty for a ledger token.
	sandboxToken string
	// upstream is the daemon connection that admitted a sandbox token, which its request must use.
	upstream net.Conn
}

// unauthorizedError is a request with no token the front honours; the client reads one text whatever the reason, which the log gets.
type unauthorizedError struct {
	reason string
}

func (e *unauthorizedError) Error() string { return e.reason }

// forbiddenError is a token whose scopes do not reach need, which is empty when no scope reaches the route.
type forbiddenError struct {
	need api.Scope
}

func (e *forbiddenError) Error() string { return "the token does not reach the route" }

// authorize lets no request reach the daemon until the token, ledger and route scope all permit it.
func (s *Server) authorize(ctx context.Context, head []byte, method string, target *url.URL) (grant, error) {
	g, err := s.authenticate(ctx, head)
	if err != nil {
		return grant{}, err
	}

	need, known := s.caps.scope(method, target)
	if !known || !covers(g.Scopes, need) {
		return g, &forbiddenError{need}
	}

	return g, nil
}

func (s *Server) authenticate(ctx context.Context, head []byte) (grant, error) {
	fields, ok := headerFields(head)
	if !ok {
		return grant{}, &unauthorizedError{"no valid token"}
	}

	scheme, token, found := strings.Cut(fields.Get("Authorization"), " ")
	if !found || !strings.EqualFold(scheme, "Bearer") {
		return grant{}, &unauthorizedError{"no valid token"}
	}
	token = strings.TrimSpace(token)
	if isSandboxToken(token) {
		return s.admitSandboxToken(ctx, token)
	}

	c, err := verify(s.signingKey, token)
	if err != nil {
		return grant{}, &unauthorizedError{"no valid token"}
	}
	if _, err := s.honoured(c.ID); err != nil {
		return grant{}, err
	}

	return grant{claims: c}, nil
}

// honoured is the ledger's record of a token it holds and nobody revoked.
func (s *Server) honoured(jti string) (ledgerEntry, error) {
	if err := s.tokens.refresh(); err != nil {
		s.log.Printf("read the ledger: %v", err)

		return ledgerEntry{}, &unauthorizedError{"the ledger is unavailable"}
	}
	entry, known := s.tokens.lookup(jti)
	if !known {
		return ledgerEntry{}, &unauthorizedError{"the token id is not in the ledger"}
	}
	if entry.Revoked {
		return ledgerEntry{}, &unauthorizedError{"the token is revoked"}
	}

	return entry, nil
}

// requestLine parses the method and the target as net/http does, on the ASCII space alone, so the front checks the route the daemon serves.
func requestLine(head []byte) (string, *url.URL, bool) {
	line, _, found := bytes.Cut(head, []byte("\r\n"))
	if !found {
		return "", nil, false
	}

	method, rest, found := strings.Cut(string(line), " ")
	uri, proto, both := strings.Cut(rest, " ")
	if !found || !both || !validMethod(method) {
		return "", nil, false
	}
	if _, _, ok := http.ParseHTTPVersion(proto); !ok {
		return "", nil, false
	}

	// A CONNECT to a host:port is an authority alone, which net/http parses behind a scheme it then drops.
	authority := method == http.MethodConnect && !strings.HasPrefix(uri, "/")
	if authority {
		uri = "http://" + uri
	}
	target, err := url.ParseRequestURI(uri)
	if err != nil {
		return "", nil, false
	}
	if authority {
		target.Scheme = ""
	}

	return method, target, true
}

// methodChars are the bytes RFC 9110 allows in a method, the set net/http checks.
const methodChars = "!#$%&'*+-.^_`|~0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

// validMethod reports whether method is an RFC 9110 token: Trim leaves nothing only when every byte is in the set.
func validMethod(method string) bool {
	return method != "" && strings.Trim(method, methodChars) == ""
}

// deny answers why a request does not go on to the daemon, and closes.
func (s *Server) deny(conn net.Conn, sub string, err error) {
	var refused *unauthorizedError
	if errors.As(err, &refused) {
		s.refuse(conn, refused.reason)

		return
	}
	var denied *forbiddenError
	if errors.As(err, &denied) {
		s.forbid(conn, sub, denied.need)

		return
	}

	s.log.Printf("reach the daemon for %s: %v", conn.RemoteAddr(), err)
	s.answer(conn, "502 Bad Gateway", `{"error":{"code":"internal","message":"the shard daemon does not answer on its socket"}}`)
}

// reject answers 400 and closes. The daemon would refuse the line too, so nothing is dialed.
func (s *Server) reject(conn net.Conn) {
	s.log.Printf("rejected the connection from %s: the request line does not parse", conn.RemoteAddr())
	s.answer(conn, "400 Bad Request", badRequestLine)
}

// refuse answers 401 and closes. Nothing is dialed, so a request with no valid token never reaches the daemon.
func (s *Server) refuse(conn net.Conn, reason string) {
	s.log.Printf("refused the connection from %s: %s", conn.RemoteAddr(), reason)
	s.answer(conn, "401 Unauthorized", unauthorized)
}

// forbid answers 403 and closes. The token is valid but lacks need, or no scope reaches the route, so nothing is dialed.
func (s *Server) forbid(conn net.Conn, sub string, need api.Scope) {
	if need == "" {
		s.log.Printf("forbade %s as %s: no scope reaches the route", conn.RemoteAddr(), sub)
		s.answer(conn, "403 Forbidden", unrouted)

		return
	}
	s.log.Printf("forbade %s as %s: the route needs %s", conn.RemoteAddr(), sub, need)
	s.answer(conn, "403 Forbidden", forbidden(need))
}

// limit answers 429 and closes. The token is valid but holds its share of the connections, or all of them do, so nothing is dialed.
func (s *Server) limit(conn net.Conn, sub string, limited *ConnectionLimitError) {
	s.refusals.Printf(sourceOf(conn.RemoteAddr()), "refused %s as %s: %v", conn.RemoteAddr(), sub, limited)
	s.answer(conn, "429 Too Many Requests", limited.body())
}

func (s *Server) answer(conn net.Conn, status, body string) {
	head := fmt.Sprintf("HTTP/1.1 %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", status, len(body)+1)
	if _, err := io.WriteString(conn, head+body+"\n"); !quiet(err) {
		s.log.Printf("answer %s to %s: %v", status, conn.RemoteAddr(), err)

		return
	}

	if err := closeWrite(conn); err != nil {
		s.log.Printf("end the answer %s to %s: %v", status, conn.RemoteAddr(), err)

		return
	}
	if err := linger(conn); err != nil {
		s.log.Printf("after the answer %s to %s: %v", status, conn.RemoteAddr(), err)
	}
}

// headerFields parses the head into the request headers, so the front reads the ones it needs.
func headerFields(head []byte) (textproto.MIMEHeader, bool) {
	headers := textproto.NewReader(bufio.NewReader(bytes.NewReader(head)))
	if _, err := headers.ReadLine(); err != nil {
		return nil, false
	}

	fields, err := headers.ReadMIMEHeader()
	if err != nil {
		return nil, false
	}

	return fields, true
}

// proxy replays the head and copies both ways. A handshake keeps its own Connection header so the daemon
// owns that connection; every other request is forced closed, so the front checks the next one too.
func (s *Server) proxy(client, upstream net.Conn, head []byte) error {
	if isHandshake(head) {
		return spliceUpgrade(client, upstream, head)
	}

	return splice(client, upstream, setConnectionClose(head))
}

// isHandshake reports whether the head is the WebSocket opening handshake, the one request the front
// does not force closed. It mirrors isHandshake() in services/api, so the front and the daemon agree on
// what an upgrade is: a lone Upgrade header is not enough to skip the Connection: close rewrite.
func isHandshake(head []byte) bool {
	fields, ok := headerFields(head)
	if !ok {
		return false
	}

	return hasToken(fields.Get("Connection"), "upgrade") &&
		hasToken(fields.Get("Upgrade"), "websocket") &&
		fields.Get("Sec-WebSocket-Version") == "13" &&
		fields.Get("Sec-WebSocket-Key") != ""
}

// hasToken reports whether a comma-separated header names token, in any case.
func hasToken(header, token string) bool {
	for part := range strings.SplitSeq(header, ",") {
		if strings.EqualFold(strings.TrimSpace(part), token) {
			return true
		}
	}

	return false
}

// stampScopes drops every header the client sent that only the front may set, then appends the token's scopes and the other stamps.
func stampScopes(head []byte, scopes []string, stamps ...string) []byte {
	trimmed := bytes.TrimSuffix(head, []byte("\r\n\r\n"))
	lines := bytes.Split(trimmed, []byte("\r\n"))

	kept := lines[:1] // the request line carries no header name.
	for _, line := range lines[1:] {
		if stamped(line) {
			continue
		}

		kept = append(kept, line)
	}
	kept = append(kept, []byte(api.ScopesHeader+": "+strings.Join(scopes, ",")))
	for _, stamp := range stamps {
		kept = append(kept, []byte(stamp))
	}

	return append(bytes.Join(kept, []byte("\r\n")), "\r\n\r\n"...)
}

// setConnectionClose drops any Connection header the client sent and appends Connection: close.
func setConnectionClose(head []byte) []byte {
	trimmed := bytes.TrimSuffix(head, []byte("\r\n\r\n"))
	lines := bytes.Split(trimmed, []byte("\r\n"))

	kept := lines[:1] // the request line carries no header name.
	for _, line := range lines[1:] {
		if hasHeaderName(line, "Connection") {
			continue
		}

		kept = append(kept, line)
	}
	kept = append(kept, []byte("Connection: close"))

	return append(bytes.Join(kept, []byte("\r\n")), "\r\n\r\n"...)
}

// hasHeaderName reports whether a header line names field, whatever its case and whatever its value.
func hasHeaderName(line []byte, field string) bool {
	name, _, found := bytes.Cut(line, []byte(":"))
	if !found {
		return false
	}

	return strings.EqualFold(strings.TrimSpace(string(name)), field)
}

// splice replays the head the front read and then copies both ways until the daemon's answer ends.
func splice(client, upstream net.Conn, head []byte) error {
	if _, err := upstream.Write(head); err != nil {
		return fmt.Errorf("replay the request head onto the daemon socket: %w", err)
	}

	return copyBothWays(client, upstream)
}

// spliceUpgrade replays a handshake and reads the daemon's status line first. A 101 becomes the two-way
// copy; any other answer ends after that one response, so no request pipelined behind it reaches the daemon.
func spliceUpgrade(client, upstream net.Conn, head []byte) error {
	if _, err := upstream.Write(head); err != nil {
		return fmt.Errorf("replay the upgrade head onto the daemon socket: %w", err)
	}

	status, err := readStatusLine(upstream)
	if err != nil {
		return err
	}
	if _, err := client.Write(status); err != nil {
		return fmt.Errorf("relay the response status line to the client: %w", err)
	}

	if isSwitchingProtocols(status) {
		return copyBothWays(client, upstream)
	}

	return endOneResponse(client, upstream)
}

// endOneResponse relays the rest of a single daemon response and ends. It half-closes the send side, so the
// daemon reads EOF and closes, and it never forwards the client, so a pipelined request cannot reach the daemon.
func endOneResponse(client, upstream net.Conn) error {
	if err := closeWrite(upstream); err != nil {
		return fmt.Errorf("half-close the daemon socket after a non-101 answer: %w", err)
	}

	if err := forward(client, upstream); err != nil {
		return err
	}

	return linger(client)
}

// linger drops what the client still sends until it closes or lingerFor passes, so an unread request does not make the close a reset that destroys the answer.
func linger(conn net.Conn) error {
	if err := conn.SetReadDeadline(time.Now().Add(lingerFor)); err != nil {
		return fmt.Errorf("set the deadline of the drain: %w", err)
	}
	if _, err := io.Copy(io.Discard, conn); !quiet(err) {
		return fmt.Errorf("drain the client before the close: %w", err)
	}

	return nil
}

// closeWrite half-closes conn when it can, so the far end reads EOF.
func closeWrite(conn net.Conn) error {
	half, ok := conn.(interface{ CloseWrite() error })
	if !ok {
		return nil
	}
	if err := half.CloseWrite(); !quiet(err) {
		return err
	}

	return nil
}

// copyBothWays copies each direction until the daemon's answer ends, then ends the other copier's read and drains the client.
func copyBothWays(client, upstream net.Conn) error {
	sent := make(chan error, 1)
	go func() { sent <- forward(upstream, client) }()

	received := forward(client, upstream)

	// The other copier blocks on a client with nothing more to say, so its read ends here.
	if err := client.SetReadDeadline(time.Now()); err != nil {
		return errors.Join(received, fmt.Errorf("end the read of %s: %w", client.RemoteAddr(), err))
	}
	ended := <-sent

	// A copier the deadline beat to a pipelined request leaves it unread, and a close over unread bytes is a reset.
	return errors.Join(received, ended, linger(client))
}

// readStatusLine reads the daemon's response status line one byte at a time, so nothing past it is consumed and the splice that may follow loses no bytes.
func readStatusLine(r io.Reader) ([]byte, error) {
	line := make([]byte, 0, 64)
	one := make([]byte, 1)

	for {
		n, err := r.Read(one)
		if n > 0 {
			line = append(line, one[0])
			if bytes.HasSuffix(line, []byte("\n")) {
				return line, nil
			}
			if len(line) >= headBytes {
				return nil, fmt.Errorf("the response status line is longer than %d bytes", headBytes)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("read the response status line: %w", err)
		}
	}
}

// isSwitchingProtocols reports whether the status line is a 101, the one answer that keeps the connection.
func isSwitchingProtocols(status []byte) bool {
	fields := bytes.Fields(status)

	return len(fields) >= 2 && string(fields[1]) == "101"
}

// forward copies one direction and half-closes the far end, so the side that reads sees the end of it.
func forward(dst, src net.Conn) error {
	_, err := io.Copy(dst, src)
	if quiet(err) {
		err = nil
	}

	return errors.Join(err, closeWrite(dst))
}

// quiet reports the ends that are how a proxied connection stops, rather than a failure to report.
func quiet(err error) bool {
	if err == nil {
		return true
	}

	// Darwin answers a write to a unix socket whose peer shut down with ENOTCONN where Linux answers EPIPE (SHARD-626).
	return errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) || errors.Is(err, os.ErrDeadlineExceeded) ||
		errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ENOTCONN)
}
