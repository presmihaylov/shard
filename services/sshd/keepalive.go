package sshd

import (
	"fmt"
	"time"

	"golang.org/x/crypto/ssh"
)

const (
	// probeEvery is how long a client may say nothing before it is asked whether it is still there.
	probeEvery = 30 * time.Second
	// goneAfter is how long a client may leave that unanswered before its connection ends.
	goneAfter = 3 * time.Minute
)

// goneError is why the daemon closed a connection whose client no longer answers.
type goneError struct {
	sandbox string
	quiet   time.Duration
}

func (e *goneError) Error() string {
	return fmt.Sprintf("closed the ssh connection into sandbox %s, whose client answered nothing for %s", e.sandbox, e.quiet)
}

// probe ends a connection whose client left without closing it; one that only reads no output still answers.
func (c *connection) probe(conn ssh.Conn) {
	answered := make(chan error, 1)
	asked := false
	tick := time.NewTicker(c.srv.probeEvery)
	defer tick.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case err := <-answered:
			asked = false
			if err != nil {
				if !gone(err) {
					c.srv.report(fmt.Sprintf("ssh: sandbox %s: ask the client whether it is there: %v", c.opts.Sandbox, err))
				}

				return
			}
		case <-tick.C:
			quiet := c.in.quiet()
			if quiet >= c.srv.goneAfter {
				c.in.end(&goneError{sandbox: c.opts.Sandbox, quiet: c.srv.goneAfter})

				return
			}
			// The send waits for the answer, so it runs apart; the end of the connection ends it.
			if quiet >= c.srv.probeEvery && !asked {
				asked = true
				go func() {
					_, _, err := conn.SendRequest("keepalive@openssh.com", true, nil)
					answered <- err
				}()
			}
		}
	}
}

// quiet is how long the client has sent nothing.
func (in *intake) quiet() time.Duration {
	in.mu.Lock()
	defer in.mu.Unlock()

	return time.Since(in.lastRead)
}
