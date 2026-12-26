package sshd

import (
	"fmt"
	"sync"
)

// The caps on what ssh holds at once: with maxHeld they keep all of ssh near 1 GiB, and one sandbox near a fifth of it.
const (
	// maxSessions is OpenSSH's own MaxSessions default; every session also takes one of the sandbox's exec slots.
	maxSessions = 10
	maxForwards = 64

	maxTokenConnections   = 64
	maxSandboxConnections = 32
	maxConnections        = 256

	maxTokenForwards   = 256
	maxSandboxForwards = 128
	maxAllForwards     = 512
)

// LimitError is a connection or a forward past what one token, one sandbox or the whole daemon holds open at once.
type LimitError struct {
	// What is the plural noun of what ran out.
	What string
	// Holder is whose cap it is, as the refusal's subject.
	Holder string
	Limit  int
}

func (e *LimitError) Error() string {
	return fmt.Sprintf("%s has %d %s open, the most it has at once: close one and try again", e.Holder, e.Limit, e.What)
}

func (e *LimitError) Public() string { return e.Error() }

// quota counts what is open per token, per sandbox and in all.
type quota struct {
	what                       string
	perToken, perSandbox, most int

	mu        sync.Mutex
	tokens    map[string]int
	sandboxes map[string]int
	all       int
}

func newQuota(what string, perToken, perSandbox, most int) *quota {
	return &quota{what: what, perToken: perToken, perSandbox: perSandbox, most: most, tokens: map[string]int{}, sandboxes: map[string]int{}}
}

// take claims one for token in sandbox until release, which frees it once however often it runs. No token is root on the socket.
func (q *quota) take(token, sandbox string) (release func(), err error) {
	q.mu.Lock()
	defer q.mu.Unlock()

	if token != "" && q.tokens[token] >= q.perToken {
		return nil, &LimitError{What: q.what, Holder: "the token", Limit: q.perToken}
	}
	if q.sandboxes[sandbox] >= q.perSandbox {
		return nil, &LimitError{What: q.what, Holder: "sandbox " + sandbox, Limit: q.perSandbox}
	}
	if q.all >= q.most {
		return nil, &LimitError{What: q.what, Holder: "the daemon", Limit: q.most}
	}
	q.add(token, sandbox, 1)

	return sync.OnceFunc(func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		q.add(token, sandbox, -1)
	}), nil
}

func (q *quota) add(token, sandbox string, n int) {
	q.all += n
	count(q.tokens, token, n)
	count(q.sandboxes, sandbox, n)
}

func count(held map[string]int, key string, n int) {
	held[key] += n
	if held[key] == 0 {
		delete(held, key)
	}
}

// Admit claims one connection of token into sandbox, before the client is told it has one.
func (s *Server) Admit(token, sandbox string) (release func(), err error) {
	return s.connections.take(token, sandbox)
}
