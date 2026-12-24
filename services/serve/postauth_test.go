package serve

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/presmihaylov/shard/models"
)

func TestThePostAuthCapCountsInTotalAndPerToken(t *testing.T) {
	gate := newPostAuth(3, 2, 1000)

	for i := range 2 {
		if limited := gate.enter("a"); limited != nil {
			t.Fatalf("connection %d of one token did not fit a per-token cap of 2: %v", i+1, limited)
		}
	}
	if limited := gate.enter("a"); limited == nil || limited.All || limited.Limit != 2 {
		t.Fatalf("a third connection of one token answered %v, want the per-token cap of 2", limited)
	}
	if limited := gate.enter("b"); limited != nil {
		t.Fatalf("a connection of a second token did not fit: %v", limited)
	}
	if limited := gate.enter("b"); limited == nil || !limited.All || limited.Limit != 3 {
		t.Fatalf("a fourth connection answered %v, want the total cap of 3", limited)
	}

	gate.leave("a")
	if limited := gate.enter("b"); limited != nil {
		t.Errorf("the slot a connection left was not given to the next one: %v", limited)
	}
}

func TestThePostAuthCapsStayUnderHalfOfWhatTheFdLimitCarries(t *testing.T) {
	for _, c := range []struct {
		total, perToken, carried int
		wantTotal, wantPerToken  int
	}{
		{total: DefaultConnections, perToken: DefaultConnectionsPerToken, carried: 262112, wantTotal: DefaultConnections, wantPerToken: DefaultConnectionsPerToken},
		{total: DefaultConnections, perToken: DefaultConnectionsPerToken, carried: 480, wantTotal: 240, wantPerToken: 240},
		{total: 10, perToken: 4, carried: 1, wantTotal: 1, wantPerToken: 1},
	} {
		gate := newPostAuth(c.total, c.perToken, c.carried)
		if gate.total != c.wantTotal || gate.perToken != c.wantPerToken {
			t.Errorf("caps of %d and %d under %d carried gave %d and %d, want %d and %d", c.total, c.perToken, c.carried, gate.total, gate.perToken, c.wantTotal, c.wantPerToken)
		}
	}
}

func TestTheConnectionCapsDefaultAtZeroAndRefuseANegative(t *testing.T) {
	total, perToken, err := connectionCaps(Config{})
	if err != nil || total != DefaultConnections || perToken != DefaultConnectionsPerToken {
		t.Fatalf("no caps gave %d and %d, %v, want the defaults %d and %d", total, perToken, err, DefaultConnections, DefaultConnectionsPerToken)
	}
	if _, _, err := connectionCaps(Config{MaxConnectionsPerToken: -1}); err == nil {
		t.Error("a negative cap per token was taken")
	}
}

// One token held unbounded streams open past the pre-auth cap, so the front and the daemon ran out of fds.
func TestATokenPastItsShareOfConnectionsGets429AndOthersDoNot(t *testing.T) {
	up := fakeDaemon(t)
	env := newTokenEnv(t)
	address := frontWith(t, up.root, env.secret, func(s *Server, listener net.Listener) net.Listener {
		s.postAuth = newPostAuth(3, 2, 1000)

		return listener
	})
	first, second := mint(t, env, "first"), mint(t, env, "second")

	streams := []*websocket.Conn{openStream(t, address, first), openStream(t, address, first)}
	assertLimited(t, address, first, "the token holds 2 connections")
	streams = append(streams, openStream(t, address, second))
	assertLimited(t, address, second, "shard serve holds 3 authorized connections")

	// The echo ends the stream on the fake daemon, so its slot goes back.
	endStream(t, streams[0])
	deadline := time.Now().Add(2 * time.Second)
	for {
		conn, refused, err := dialStream(t, address, first)
		if err == nil {
			streams[0] = conn

			break
		}
		if refused.status != http.StatusTooManyRequests || time.Now().After(deadline) {
			t.Fatalf("the slot of an ended stream was not given back: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, conn := range streams {
		endStream(t, conn)
	}
}

func openStream(t *testing.T, address, token string) *websocket.Conn {
	t.Helper()

	conn, _, err := dialStream(t, address, token)
	if err != nil {
		t.Fatalf("open a stream inside the cap: %v", err)
	}
	t.Cleanup(func() { conn.CloseNow() })

	return conn
}

// refusal is the status and the body of a handshake the front refused.
type refusal struct {
	status int
	body   []byte
}

func dialStream(t *testing.T, address, token string) (*websocket.Conn, refusal, error) {
	t.Helper()

	header := http.Header{"Authorization": {"Bearer " + token}}
	//nolint:bodyclose // websocket.Dial owns the body of the response it answers.
	conn, resp, err := websocket.Dial(t.Context(), "ws://"+address+"/v0/sandboxes/sandbox1/processes/web/logs?follow=true", &websocket.DialOptions{HTTPHeader: header})
	if err == nil {
		return conn, refusal{}, nil
	}
	if resp == nil {
		return nil, refusal{}, err
	}
	body, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		t.Fatalf("read the refusal: %v", readErr)
	}

	return nil, refusal{status: resp.StatusCode, body: body}, err
}

func assertLimited(t *testing.T, address, token, want string) {
	t.Helper()

	conn, refused, err := dialStream(t, address, token)
	if err == nil {
		conn.CloseNow()
		t.Fatalf("a stream past the cap opened, want 429 %q", want)
	}
	if refused.status != http.StatusTooManyRequests {
		t.Fatalf("a stream past the cap answered %v, want 429", err)
	}
	var answer struct {
		Error struct {
			Code    models.Code `json:"code"`
			Message string      `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(refused.body, &answer); err != nil {
		t.Fatalf("the 429 body %q does not decode: %v", refused.body, err)
	}
	if answer.Error.Code != models.CodeConnectionLimit || !strings.Contains(answer.Error.Message, want) {
		t.Errorf("the 429 answered %s %q, want %s naming %q", answer.Error.Code, answer.Error.Message, models.CodeConnectionLimit, want)
	}
}

// endStream sends the one message the fake daemon echoes before it closes.
func endStream(t *testing.T, conn *websocket.Conn) {
	t.Helper()

	if err := conn.Write(t.Context(), websocket.MessageBinary, []byte("up")); err != nil {
		t.Fatalf("write on the stream: %v", err)
	}
	if _, _, err := conn.Read(t.Context()); err != nil {
		t.Fatalf("read the echo: %v", err)
	}
	var closed websocket.CloseError
	if _, _, err := conn.Read(t.Context()); !errors.As(err, &closed) {
		t.Fatalf("the stream ended with %v, want the fake daemon's close", err)
	}
}
