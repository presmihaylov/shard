package sshd

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/splice"
)

// dialBudget is a host port forward's own bound on the reach into the sandbox.
const dialBudget = 15 * time.Second

// drainBudget bounds how long a closed channel's last bytes may wait on a guest that stopped reading.
var drainBudget = 10 * time.Second

// loopback is every name of the sandbox's own loopback a -L may target; nothing else is reachable through it.
var loopback = map[string]bool{"localhost": true, "127.0.0.1": true, "::1": true}

func (c *connection) openForward(ch ssh.NewChannel, wg *sync.WaitGroup) {
	var msg struct {
		Host       string
		Port       uint32
		OriginHost string
		OriginPort uint32
	}
	if err := ssh.Unmarshal(ch.ExtraData(), &msg); err != nil {
		c.reject(ch, ssh.ConnectionFailed, "the forward names no destination shard can read")

		return
	}
	if !loopback[msg.Host] {
		c.reject(ch, ssh.Prohibited, fmt.Sprintf("shard forwards only to the sandbox's own loopback, not to %s: use localhost", msg.Host))

		return
	}
	if msg.Port == 0 || msg.Port > math.MaxUint16 {
		c.reject(ch, ssh.ConnectionFailed, fmt.Sprintf("%d is no TCP port", msg.Port))

		return
	}
	port := uint16(msg.Port)
	if !acquire(c.forwards) {
		c.reject(ch, ssh.ResourceShortage, fmt.Sprintf("this connection has %d forwards open already", maxForwards))

		return
	}
	release, err := c.srv.forwards.take(c.opts.Token, c.opts.Sandbox)
	if err != nil {
		<-c.forwards
		c.reject(ch, ssh.ResourceShortage, err.Error())

		return
	}

	wg.Go(func() {
		defer func() {
			release()
			<-c.forwards
		}()
		c.forward(ch, port)
	})
}

// forward dials before it accepts, so a port nothing listens on is the client's open failure, as with sshd.
func (c *connection) forward(ch ssh.NewChannel, port uint16) {
	ctx, cancel := context.WithTimeout(c.ctx, dialBudget)
	upstream, err := c.srv.sandboxes.DialPort(ctx, c.opts.Sandbox, port)
	cancel()
	if err != nil {
		c.reject(ch, ssh.ConnectionFailed, c.unreached(port, err))

		return
	}

	from := c.streamsOf()
	defer from.stop()
	channel, reqs, err := ch.Accept()
	if err != nil {
		c.srv.report(fmt.Sprintf("ssh: sandbox %s: accept a forward to port %d: %v", c.opts.Sandbox, port, errors.Join(err, upstream.Close())))

		return
	}
	in := &drained{Channel: channel, data: counted{Reader: channel, consumer: from.data}, eof: make(chan struct{})}
	spliced := make(chan struct{})
	var teardown sync.WaitGroup
	teardown.Go(func() { c.drain(counted{Reader: channel.Stderr(), consumer: from.stderr}, from.closed) })
	teardown.Go(func() {
		// The requests end once the channel closes, by the client or with the connection.
		each(from.requests, reqs, payloadOf, func(req *ssh.Request) {
			if err := req.Reply(false, nil); err != nil && !gone(err) {
				c.srv.report(fmt.Sprintf("ssh: sandbox %s: answer a request on a forward: %v", c.opts.Sandbox, err))
			}
		})
		close(from.closed)
		select {
		case <-spliced:
			return
		case <-in.eof:
		case <-c.ctx.Done():
		case <-time.After(drainBudget):
		}
		// Nothing the guest sends can reach the client now, so a guest that holds its side open must not hold the forward.
		if err := quiet(upstream.Close()); err != nil {
			c.srv.report(fmt.Sprintf("ssh: sandbox %s: close a forward to port %d: %v", c.opts.Sandbox, port, err))
		}
	})

	err = splice.Conns(in, upstream)
	close(spliced)
	c.drain(in.data, from.closed)
	teardown.Wait()
	if err != nil {
		c.srv.report(fmt.Sprintf("ssh: sandbox %s: a forward to port %d broke: %v", c.opts.Sandbox, port, err))
	}
}

// drained is a forward's channel that says when the client's side ended, after io.Copy wrote every byte before it upstream.
type drained struct {
	ssh.Channel
	data counted
	eof  chan struct{}
	once sync.Once
}

func (d *drained) Read(p []byte) (int, error) {
	n, err := d.data.Read(p)
	if err != nil {
		d.once.Do(func() { close(d.eof) })
	}

	return n, err
}

// unreached says why a dial into the sandbox failed, as a host port forward words it.
func (c *connection) unreached(port uint16, err error) string {
	if errors.Is(err, syscall.ECONNREFUSED) {
		return fmt.Sprintf("nothing listens on 127.0.0.1:%d in the sandbox", port)
	}
	if errors.Is(err, models.ErrUnsupported) {
		return "the sandbox runs a shard-init from before port forwards: stop and start it"
	}

	return c.opts.Explain(err)
}
