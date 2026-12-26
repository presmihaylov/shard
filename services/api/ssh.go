package api

import (
	"context"
	"errors"
	"net"
	"net/http"

	"github.com/coder/websocket"
	"github.com/danielgtaylor/huma/v2"

	"github.com/presmihaylov/shard/services/sandbox"
	"github.com/presmihaylov/shard/services/sshd"
)

// SSHHostKeyHeader carries the daemon's ssh host key on the 101, as the authorized_keys line a client pins.
const SSHHostKeyHeader = "Shard-SSH-Host-Key"

// SSHServer speaks ssh over the stream an upgrade hands it, into the one sandbox the route named.
type SSHServer interface {
	HostKey() string
	// Admit claims one connection of token into sandbox until release, or refuses it past a limit.
	Admit(token, sandbox string) (release func(), err error)
	Serve(ctx context.Context, conn net.Conn, opts sshd.Options) error
}

// describeSSH names the one answer of openSSH, the 101 whose messages carry the ssh bytes.
func describeSSH(_ huma.Registry, op *huma.Operation) {
	op.Description = "One sandbox takes at most 32 connections at once, one token 64 and the daemon 256, past which the answer is 429 connection_limit. A connection runs at most 10 sessions and forwards 64 ports. Ssh takes at most 16 of a sandbox's 32 running execs, so the exec routes always keep the other half. A command still running when its connection ends gets a hangup and, five seconds later, a kill; what ignores the hangup or left the session, as nohup, setsid and tmux do, stays and keeps its place among the 16 until it ends, so end it from inside the sandbox. A lost connection hangs up its commands, and a daemon restart leaves them running. A command and the ssh user must be UTF-8. The daemon holds at most 256 KiB of a command's output that the client has not read yet, and then the command waits, for as long as the client is there. Once nothing reads the output at the client, as after a pipe into head, the output is dropped, and a second later its stdout is a broken pipe, which on Sysbox and runc ends the shell around the command too; a command with a terminal is hung up instead. A client that answers nothing at all for 3 minutes is taken as lost."
	op.Responses["101"] = &huma.Response{
		Description: "A WebSocket whose binary messages carry one ssh connection, byte for byte. The ssh user is the Unix user commands run as; the token was the check, so ssh asks for no key or password. The connection ends when the sandbox is removed. On Sysbox a user added while the sandbox runs is known by name only after a stop and a start.",
		Headers: map[string]*huma.Header{
			SSHHostKeyHeader: {Description: "The daemon's ssh host key as an authorized_keys line, the same for every sandbox, which the client pins before it speaks ssh.", Schema: text()},
		},
	}
}

// openSSH serves one ssh connection into a running sandbox over the WebSocket the client opens; every refusal comes before the 101.
func (h *Handler) openSSH(w http.ResponseWriter, r *http.Request) {
	id, removed, err := h.lifecycle.ReadyForSSH(r.Context(), r.PathValue("id"))
	if err != nil {
		h.writeError(w, r, err)

		return
	}

	if !isHandshake(r) {
		h.writeError(w, r, &sandbox.RequestError{Err: errors.New("this route only opens a WebSocket that carries ssh: connect with shard ssh, or with ssh through shard ssh-proxy")})

		return
	}

	token := sshToken(r)
	release, err := h.ssh.Admit(token, id)
	if err != nil {
		h.writeError(w, r, err)

		return
	}
	defer release()

	w.Header().Set(SSHHostKeyHeader, h.ssh.HostKey())
	conn, err := websocket.Accept(w, r, nil)
	// The library answered the handshake with its own refusal, so the daemon's log is the one place left.
	if err != nil {
		h.log.Printf("api: ssh into sandbox %s: open the WebSocket: %v", id, err)

		return
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go func() {
		select {
		case <-removed:
			cancel()
		case <-ctx.Done():
		}
	}()

	stream := websocket.NetConn(ctx, conn, websocket.MessageBinary)
	opts := sshd.Options{Sandbox: id, Token: token, Explain: func(err error) string {
		_, code := classify(err)

		return h.message(r, code, err)
	}}
	if err := h.ssh.Serve(ctx, stream, opts); err != nil {
		h.log.Printf("api: ssh into sandbox %s: %v", id, err)
	}
}

// sshToken names the token behind a connection for its share of the limits, and is empty for root on the socket.
func sshToken(r *http.Request) string {
	if token, limited := limitOf(r.Context()); limited {
		return token.ID
	}
	p, stamped := stampedParent(r.Header)
	if !stamped {
		return ""
	}

	return p.sealed
}
