package sshproxy

import (
	"context"
	"io"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

// A guest asks for these on a session: each would let the server use something of the sandbox's.
var refusedRequests = map[string]bool{"auth-agent-req@openssh.com": true, "x11-req": true}

// relay passes a logged-in guest's channels on until either side ends. Each channel holds what take gave until free.
func relay(ctx context.Context, down *ssh.ServerConn, chans <-chan ssh.NewChannel, reqs <-chan *ssh.Request, up *ssh.Client, take func() bool, free func()) {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()

	// A guest's -R asks here, and is refused: it would open a way into the sandbox from the server.
	wg.Go(func() { ssh.DiscardRequests(reqs) })
	// Whichever side ends first takes the other with it; the close of a connection already over says nothing.
	wg.Go(func() { _ = up.Wait(); _ = down.Close() }) //nolint:errcheck // see above
	wg.Go(func() { _ = down.Wait(); _ = up.Close() }) //nolint:errcheck // see above
	wg.Go(func() { keepalive(ctx, up) })

	for ch := range chans {
		switch ch.ChannelType() {
		case "session", "direct-tcpip":
			if !take() {
				_ = ch.Reject(ssh.ResourceShortage, "shard: too many ssh sessions and forwards are open") //nolint:errcheck // the guest is gone

				continue
			}
			wg.Go(func() {
				defer free()
				channel(ch, up)
			})
		default:
			_ = ch.Reject(ssh.Prohibited, "shard: this kind of channel is not allowed") //nolint:errcheck // the guest is gone
		}
	}
}

// keepalive ends a connection whose peer stopped answering, which the other side's own keepalives, answered here, cannot see.
func keepalive(ctx context.Context, peer ssh.Conn) {
	tick := time.NewTicker(keepaliveEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		late := time.AfterFunc(keepaliveWait, func() { _ = peer.Close() }) //nolint:errcheck // the wait returns it
		_, _, err := peer.SendRequest("keepalive@openssh.com", true, nil)
		late.Stop()
		if err != nil {
			return
		}
	}
}

// channel opens what the guest asked for on the server, so the server's own rules on commands and forwarding decide.
func channel(asked ssh.NewChannel, up *ssh.Client) {
	server, fromServer, err := up.OpenChannel(asked.ChannelType(), asked.ExtraData())
	if err != nil {
		reason, text := ssh.ConnectionFailed, "the server refused the channel"
		if refused, ok := err.(*ssh.OpenChannelError); ok { //nolint:errorlint // the library returns it bare
			reason, text = refused.Reason, refused.Message
		}
		_ = asked.Reject(reason, text) //nolint:errcheck // the guest is gone

		return
	}
	guest, fromGuest, err := asked.Accept()
	if err != nil {
		_ = server.Close() //nolint:errcheck // the guest is gone, and the connection ends with it

		return
	}

	hangup := func() { _ = up.Close() } //nolint:errcheck // the relay ends with it

	ended := make(chan struct{})
	var wg, output sync.WaitGroup
	wg.Go(func() {
		_, _ = io.Copy(server, guest) //nolint:errcheck // an ended channel
		// The end goes on too, so a command that reads to the end of its input still answers.
		_ = server.CloseWrite() //nolint:errcheck // an ended channel
	})
	output.Go(func() { _, _ = io.Copy(guest, server) })                   //nolint:errcheck // an ended channel
	output.Go(func() { _, _ = io.Copy(guest.Stderr(), server.Stderr()) }) //nolint:errcheck // an ended channel
	wg.Go(func() {
		// One end covers both streams, and a client drops a connection that writes to stderr past it.
		output.Wait()
		close(ended)
		_ = guest.CloseWrite() //nolint:errcheck // an ended channel
	})
	wg.Go(func() {
		requests(fromGuest, server, func(kind string) bool { return !refusedRequests[kind] }, nil, hangup)
		// The guest closed the channel, not only its input, so nothing waits for what the server still says.
		_ = server.Close() //nolint:errcheck // an ended channel
	})
	// The exit status is the last word: a client that reads it first would drop the output behind it.
	requests(fromServer, guest, func(string) bool { return true }, ended, hangup)
	<-ended
	_ = guest.Close()  //nolint:errcheck // an ended channel
	_ = server.Close() //nolint:errcheck // an ended channel
	wg.Wait()
}

// requests hands on each request and its answer; an exit status waits until output closes. A request left without an
// answer would block its connection for good, so hangup ends it.
func requests(from <-chan *ssh.Request, to ssh.Channel, allowed func(kind string) bool, output <-chan struct{}, hangup func()) {
	for req := range from {
		if !allowed(req.Type) {
			answer(req, false)

			continue
		}
		if output != nil && (req.Type == "exit-status" || req.Type == "exit-signal") {
			refuseUntil(output, from)
		}
		late := time.AfterFunc(answerWait, hangup)
		ok, err := to.SendRequest(req.Type, req.WantReply, req.Payload)
		late.Stop()
		answer(req, ok && err == nil)
	}
}

// refuseUntil answers what comes in before done closes, so a keepalive of the server is not left waiting with it.
func refuseUntil(done <-chan struct{}, from <-chan *ssh.Request) {
	for {
		select {
		case <-done:
			return
		case req, ok := <-from:
			if !ok {
				<-done

				return
			}
			answer(req, false)
		}
	}
}

func answer(req *ssh.Request, ok bool) {
	if req.WantReply {
		_ = req.Reply(ok, nil) //nolint:errcheck // an ended channel
	}
}
