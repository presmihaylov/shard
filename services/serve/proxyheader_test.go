package serve

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"
)

// proxyV2 builds a v2 PROXY header for client, with tlv appended to the address block as a proxy's extensions are.
func proxyV2(client netip.AddrPort, tlv []byte) []byte {
	var block []byte
	family := byte(0x11)
	if client.Addr().Is4() {
		src, dst := client.Addr().As4(), [4]byte{127, 0, 0, 1}
		block = append(append(block, src[:]...), dst[:]...)
	} else {
		src, dst := client.Addr().As16(), netip.IPv6Loopback().As16()
		block = append(append(block, src[:]...), dst[:]...)
		family = 0x21
	}
	block = binary.BigEndian.AppendUint16(block, client.Port())
	block = binary.BigEndian.AppendUint16(block, 7850)
	block = append(block, tlv...)

	header := append(append([]byte{}, proxyV2Signature...), 0x21, family)
	header = binary.BigEndian.AppendUint16(header, uint16(len(block)))

	return append(header, block...)
}

func TestReadProxyHeaderNamesTheClientAndReadsNothingPastIt(t *testing.T) {
	const next = "GET /v0/sandboxes HTTP/1.1\r\n"
	for _, c := range []struct {
		name   string
		header []byte
		want   string
	}{
		{"v1 tcp4", []byte("PROXY TCP4 198.51.100.7 127.0.0.1 51234 443\r\n"), "198.51.100.7:51234"},
		{"v1 tcp6", []byte("PROXY TCP6 2001:db8::7 ::1 51234 443\r\n"), "[2001:db8::7]:51234"},
		{"v1 tcp6 mapped", []byte("PROXY TCP6 ::ffff:198.51.100.7 ::1 51234 443\r\n"), "198.51.100.7:51234"},
		{"v2 tcp4", proxyV2(netip.MustParseAddrPort("198.51.100.7:51234"), nil), "198.51.100.7:51234"},
		{"v2 tcp6 with a tlv", proxyV2(netip.MustParseAddrPort("[2001:db8::7]:51234"), []byte{0x04, 0x00, 0x02, 'i', 'd'}), "[2001:db8::7]:51234"},
		{"v2 tcp6 mapped", proxyV2(netip.MustParseAddrPort("[::ffff:198.51.100.7]:51234"), nil), "198.51.100.7:51234"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := bytes.NewReader(append(c.header, next...))
			client, named, err := readProxyHeader(r)
			if err != nil || !named {
				t.Fatalf("readProxyHeader answered %v, %v, want the client", named, err)
			}
			if client.String() != c.want {
				t.Errorf("the header named %s, want %s", client, c.want)
			}
			if rest, _ := io.ReadAll(r); string(rest) != next {
				t.Errorf("the bytes past the header are %q, want %q", rest, next)
			}
		})
	}
}

func TestReadProxyHeaderNamesNoClientForTheProxysOwnConnection(t *testing.T) {
	local := append(append([]byte{}, proxyV2Signature...), 0x20, 0x00, 0x00, 0x00)
	for name, header := range map[string][]byte{
		"v1 unknown":                []byte("PROXY UNKNOWN\r\n"),
		"v1 unknown with addresses": []byte("PROXY UNKNOWN ffff:f...f:ffff ffff:f...f:ffff 65535 65535\r\n"),
		"v2 local":                  local,
	} {
		if _, named, err := readProxyHeader(bytes.NewReader(header)); err != nil || named {
			t.Errorf("%s: readProxyHeader answered %v, %v, want no client and no error", name, named, err)
		}
	}
}

func TestReadProxyHeaderRefusesWhatIsNotOne(t *testing.T) {
	oldVersion := append(append([]byte{}, proxyV2Signature...), 0x11, 0x11, 0x00, 0x0c)
	for name, header := range map[string]string{
		"an http request":       "GET /v0/sandboxes HTTP/1.1\r\nHost: box\r\n\r\n",
		"a v1 line too long":    "PROXY TCP4 " + strings.Repeat("1", 120) + "\r\n",
		"a v1 bad address":      "PROXY TCP4 198.51.100.999 127.0.0.1 51234 443\r\n",
		"a v1 family mismatch":  "PROXY TCP4 2001:db8::7 ::1 51234 443\r\n",
		"a v1 bad port":         "PROXY TCP4 198.51.100.7 127.0.0.1 70000 443\r\n",
		"a v1 short line":       "PROXY TCP4 198.51.100.7\r\n",
		"a v1 line cut by CRLF": "PROXY X\r\nGET / HTTP/1.1\r\n\r\n",
		"a v2 of version 1":     string(oldVersion) + strings.Repeat("\x00", 12),
	} {
		if _, _, err := readProxyHeader(strings.NewReader(header)); !errors.Is(err, errProxyHeader) {
			t.Errorf("%s: readProxyHeader answered %v, want errProxyHeader", name, err)
		}
	}
}

func TestParseTrustedProxiesTakesAddressesAndPrefixes(t *testing.T) {
	got, err := parseTrustedProxies([]string{"127.0.0.1", "10.1.2.3/8", "::1", "::ffff:192.0.2.1", "::ffff:192.0.2.1/128", "::ffff:198.51.100.0/120"})
	if err != nil {
		t.Fatalf("parseTrustedProxies: %v", err)
	}
	want := []string{"127.0.0.1/32", "10.0.0.0/8", "::1/128", "192.0.2.1/32", "192.0.2.1/32", "198.51.100.0/24"}
	for i := range want {
		if got[i].String() != want[i] {
			t.Errorf("trusted proxy %d parsed as %s, want %s", i, got[i], want[i])
		}
	}

	for _, bad := range []string{"proxy.example.com", "10.0.0.0/33", "127.0.0.1:7850"} {
		if _, err := parseTrustedProxies([]string{"127.0.0.1", bad}); err == nil {
			t.Errorf("parseTrustedProxies took %q", bad)
		}
	}

	_, err = New(Config{Root: shortRoot(t), SigningKeyFile: secretFile(t, testSecret), TrustedProxies: []string{"proxy.example.com"}})
	if err == nil || !strings.Contains(err.Error(), `trusted proxy "proxy.example.com"`) {
		t.Errorf("New with a host name for a trusted proxy answered %v, want it refused before it binds", err)
	}
}

// A proxy listed by an IPv4-mapped address or prefix matches the peer it names, which the front sees unmapped.
func TestAMappedTrustedProxyMatchesItsPeer(t *testing.T) {
	for _, listed := range []string{"::ffff:192.0.2.1", "::ffff:192.0.2.1/128", "::ffff:192.0.2.0/120"} {
		trusted, err := parseTrustedProxies([]string{listed})
		if err != nil {
			t.Fatalf("parseTrustedProxies(%s): %v", listed, err)
		}
		s := &Server{trusted: trusted}

		for _, peer := range []net.Addr{
			&net.TCPAddr{IP: net.ParseIP("192.0.2.1").To4(), Port: 40000},
			&net.TCPAddr{IP: net.ParseIP("::ffff:192.0.2.1"), Port: 40000},
		} {
			if !s.trusts(sourceOf(peer)) {
				t.Errorf("--trusted-proxy %s does not match the peer %s", listed, peer)
			}
		}
		if s.trusts(sourceOf(&net.TCPAddr{IP: net.ParseIP("192.0.3.1").To4(), Port: 40000})) {
			t.Errorf("--trusted-proxy %s matches 192.0.3.1", listed)
		}
	}
}

// awaitSettled waits until client holds n slots of gate, since each handler settles its connection on its own goroutine.
func awaitSettled(t *testing.T, gate *preAuth, client string, n int) {
	t.Helper()

	key := bucketOf(netip.MustParseAddr(client))
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		gate.mu.Lock()
		held := gate.sources[key]
		gate.mu.Unlock()
		if held == n {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("client %s never held %d slots", client, n)
}

// lockedLog collects the front's log lines across its goroutines.
type lockedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.buf.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.buf.String()
}

// behindProxy starts a front that trusts this host's loopback address, the proxy every test connection comes from.
func behindProxy(t *testing.T, root, secret string, tune func(*Server)) string {
	t.Helper()

	return frontWith(t, root, secret, func(s *Server, listener net.Listener) net.Listener {
		s.trusted = []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}
		tune(s)

		return listener
	})
}

// through opens a connection to the front as the trusted proxy does for client, and sends its PROXY header.
func through(t *testing.T, address, client string) net.Conn {
	t.Helper()

	conn := idle(t, address)
	if _, err := conn.Write(proxyV2(netip.MustParseAddrPort(client), nil)); err != nil {
		t.Fatalf("send the PROXY header for %s: %v", client, err)
	}

	return conn
}

// askThrough sends one request with token to the front as the trusted proxy does for client, and answers the response.
func askThrough(t *testing.T, address, client, token string) *http.Response {
	t.Helper()

	conn := through(t, address, client)
	req := "GET /v0/sandboxes HTTP/1.1\r\nHost: box\r\nAuthorization: Bearer " + token + "\r\n\r\n"
	if _, err := io.WriteString(conn, req); err != nil {
		t.Fatalf("send the request for %s: %v", client, err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("set the read deadline: %v", err)
	}

	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read the answer for %s: %v", client, err)
	}
	t.Cleanup(func() { resp.Body.Close() })

	return resp
}

// Behind a trusted proxy, one client's idle connections fill only that client's share, and another client still gets in.
func TestIdleConnectionsOfOneProxiedClientDoNotLockOutAnother(t *testing.T) {
	up := fakeDaemon(t)
	env := newTokenEnv(t)
	logs := &lockedLog{}
	gate := newPreAuth(8, 8, 2)
	address := behindProxy(t, up.root, env.secret, func(s *Server) {
		s.preAuth = gate
		s.log = log.New(logs, "", 0)
	})

	held := []net.Conn{through(t, address, "198.51.100.1:40001"), through(t, address, "198.51.100.1:40002")}
	awaitSettled(t, gate, "198.51.100.1", 2)
	if !closedWithin(t, through(t, address, "198.51.100.1:40003"), 2*time.Second) {
		t.Fatal("the front kept a third idle connection of a client whose cap is 2")
	}

	resp := askThrough(t, address, "198.51.100.2:40004", mint(t, env, "ci")) //nolint:bodyclose // askThrough closes the body in a cleanup
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("a second client behind the proxy got %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(logs.String(), "authorized 198.51.100.2:40004 as ci") {
		t.Errorf("the front did not log the client the header named:\n%s", logs)
	}

	for i, conn := range held {
		if closedWithin(t, conn, 100*time.Millisecond) {
			t.Errorf("the front closed idle connection %d of the first client, which is inside its cap", i+1)
		}
	}
}

// A peer the operator did not list gets no say in the source it counts as: a PROXY header from it is a bad request line.
func TestAnUntrustedPeerCannotNameItsClient(t *testing.T) {
	up := fakeDaemon(t)
	env := newTokenEnv(t)
	address := frontWith(t, up.root, env.secret, func(s *Server, listener net.Listener) net.Listener {
		s.trusted = []netip.Prefix{netip.MustParsePrefix("192.0.2.1/32")}
		s.preAuth = newPreAuth(8, 8, 2)

		return listener
	})

	for i, client := range []string{"198.51.100.1", "198.51.100.2"} {
		conn := idle(t, address)
		if _, err := io.WriteString(conn, "PROXY TCP4 "+client+" 127.0.0.1 40000 7850\r\n"); err != nil {
			t.Fatalf("send forged header %d: %v", i+1, err)
		}
	}
	forged := idle(t, address)
	if _, err := io.WriteString(forged, "PROXY TCP4 198.51.100.3 127.0.0.1 40000 7850\r\n"); err != nil {
		t.Fatalf("send the third forged header: %v", err)
	}
	if !closedWithin(t, forged, 2*time.Second) {
		t.Fatal("a forged PROXY header moved a connection out of its peer's cap of 2")
	}
}

func TestAForgedHeaderFromAnUntrustedPeerIs400AndNothingIsDialed(t *testing.T) {
	up := fakeDaemon(t)
	env := newTokenEnv(t)
	address := front(t, up.root, env.secret)

	conn := idle(t, address)
	req := "PROXY TCP4 198.51.100.1 127.0.0.1 40000 7850\r\nGET /v0/sandboxes HTTP/1.1\r\nHost: box\r\nAuthorization: Bearer " + mint(t, env, "ci") + "\r\n\r\n"
	if _, err := io.WriteString(conn, req); err != nil {
		t.Fatalf("send the request: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read the answer: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("a forged header from an untrusted peer got %d, want 400", resp.StatusCode)
	}
	if dialed := up.dialed.Load(); dialed != 0 {
		t.Errorf("the front dialed the socket %d times, want none", dialed)
	}
}

// Every connection from a trusted proxy must carry the header, so a direct request from its address cannot pick a share.
func TestATrustedProxysConnectionWithNoHeaderIs400AndNothingIsDialed(t *testing.T) {
	up := fakeDaemon(t)
	env := newTokenEnv(t)
	address := behindProxy(t, up.root, env.secret, func(*Server) {})

	resp := ask(t, address, mint(t, env, "ci")) //nolint:bodyclose // ask closes the body in a cleanup
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("a request with no PROXY header from a trusted proxy got %d, want 400", resp.StatusCode)
	}
	if dialed := up.dialed.Load(); dialed != 0 {
		t.Errorf("the front dialed the socket %d times, want none", dialed)
	}
}

// The proxy's own connection, such as a health check, names no client and counts as the proxy.
func TestAProxysOwnConnectionCountsAsTheProxy(t *testing.T) {
	up := fakeDaemon(t)
	env := newTokenEnv(t)
	logs := &lockedLog{}
	address := behindProxy(t, up.root, env.secret, func(s *Server) { s.log = log.New(logs, "", 0) })

	conn := idle(t, address)
	local := append(append([]byte{}, proxyV2Signature...), 0x20, 0x00, 0x00, 0x00)
	req := "GET /v0/sandboxes HTTP/1.1\r\nHost: box\r\nAuthorization: Bearer " + mint(t, env, "probe") + "\r\n\r\n"
	if _, err := conn.Write(append(local, req...)); err != nil {
		t.Fatalf("send the request: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read the answer: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("the proxy's own request got %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(logs.String(), "authorized 127.0.0.1:") {
		t.Errorf("the front did not count the LOCAL connection as the proxy:\n%s", logs)
	}
}

// One deadline covers the PROXY header and the request head, so a connection gains no time by sending the header late.
func TestTheHeadTimeoutCoversThePROXYHeader(t *testing.T) {
	up := fakeDaemon(t)
	env := newTokenEnv(t)
	address := behindProxy(t, up.root, env.secret, func(s *Server) { s.headTimeout = 500 * time.Millisecond })

	silent := idle(t, address)
	if closedWithin(t, silent, 100*time.Millisecond) {
		t.Fatal("the front closed a silent proxied connection before its head timeout")
	}
	if !closedWithin(t, silent, 2*time.Second) {
		t.Fatal("the front kept a proxied connection that sent no PROXY header past its head timeout")
	}

	late := idle(t, address)
	time.Sleep(300 * time.Millisecond)
	if _, err := late.Write(proxyV2(netip.MustParseAddrPort("198.51.100.1:40001"), nil)); err != nil {
		t.Fatalf("send the late PROXY header: %v", err)
	}
	start := time.Now()
	if !closedWithin(t, late, 2*time.Second) {
		t.Fatal("the front kept a connection that sent its PROXY header and then nothing")
	}
	if waited := time.Since(start); waited > 400*time.Millisecond {
		t.Errorf("the front waited %s past a late PROXY header, so the header restarted the head timeout", waited)
	}
}
