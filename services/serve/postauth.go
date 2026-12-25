package serve

import (
	"fmt"
	"sync"

	"github.com/presmihaylov/shard/models"
)

const (
	// DefaultConnectionsPerToken is four times the 256 execs a daemon runs at once, so one client with an attach on every exec and a follow on many sandboxes stays far under it.
	DefaultConnectionsPerToken = 1024
	// DefaultConnections bounds the connections every valid token holds together, each up to six fds once spliced.
	DefaultConnections = 4096
)

// ConnectionLimitError is a connection past the authorized connections one token, or every token together, holds at once.
type ConnectionLimitError struct {
	Limit int
	// All is a refusal by the bound across every token, not by the token's own.
	All bool
}

func (e *ConnectionLimitError) Error() string {
	if e.All {
		return fmt.Sprintf("shard serve holds %d authorized connections, the most it holds at once: close one and try again", e.Limit)
	}

	return fmt.Sprintf("the token holds %d connections, the most one token holds at once: close one and try again", e.Limit)
}

// body is the whole answer to a connection past a cap: the socket is never dialed for it.
func (e *ConnectionLimitError) body() string {
	return fmt.Sprintf(`{"error":{"code":%q,"message":%q}}`, models.CodeConnectionLimit, e.Error())
}

// postAuth counts the connections a valid token holds open, in total and per token, since they leave the pre-auth cap.
type postAuth struct {
	total    int
	perToken int

	mu     sync.Mutex
	held   int
	tokens map[string]int
}

// streamFDs is what one authorized stream can hold: its two sockets, and on Linux a splice pipe of two fds for each direction.
const streamFDs = 6

// newPostAuth keeps total within half of the fd limit, which carried counts in pairs, so a token flood leaves fds for the clients still showing theirs.
func newPostAuth(total, perToken, carried int) *postAuth {
	total = max(min(total, carried/streamFDs), 1)

	return &postAuth{total: total, perToken: min(perToken, total), tokens: map[string]int{}}
}

// enter takes a slot for a connection of the token id, or answers the cap it is past.
func (p *postAuth) enter(id string) *ConnectionLimitError {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.tokens[id] >= p.perToken {
		return &ConnectionLimitError{Limit: p.perToken}
	}
	if p.held >= p.total {
		return &ConnectionLimitError{Limit: p.total, All: true}
	}
	p.held++
	p.tokens[id]++

	return nil
}

func (p *postAuth) leave(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.held--
	p.tokens[id]--
	if p.tokens[id] == 0 {
		delete(p.tokens, id)
	}
}
