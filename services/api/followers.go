package api

import (
	"cmp"
	"fmt"
	"sync"
)

// The log follows the daemon holds open at once by default, per sandbox and in all: each holds a socket, a goroutine and often an open log file.
const (
	DefaultMaxFollowersPerSandbox = 64
	DefaultMaxFollowers           = 1024
)

// followers counts the open log follows, so one caller cannot spend the daemon's descriptors on them.
type followers struct {
	perSandbox, all int

	mu    sync.Mutex
	open  map[string]int
	total int
}

func newFollowers(perSandbox, all int) *followers {
	return &followers{perSandbox: cmp.Or(perSandbox, DefaultMaxFollowersPerSandbox), all: cmp.Or(all, DefaultMaxFollowers), open: map[string]int{}}
}

// take holds one follow of sandbox id, named name in a refusal; the caller releases it once the stream ends.
func (f *followers) take(id, name string) (func(), error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.open[id] >= f.perSandbox {
		return nil, &FollowLimitError{Sandbox: name, Limit: f.perSandbox}
	}
	if f.total >= f.all {
		return nil, &FollowLimitError{Sandbox: name, Limit: f.all, Daemon: true}
	}
	f.open[id]++
	f.total++

	var once sync.Once

	return func() { once.Do(func() { f.release(id) }) }, nil
}

func (f *followers) release(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.total--
	f.open[id]--
	if f.open[id] == 0 {
		delete(f.open, id)
	}
}

// FollowLimitError is a log follow past what one sandbox, or the whole daemon, holds open at once.
type FollowLimitError struct {
	// Sandbox is the name the user gave it, else its id.
	Sandbox string
	Limit   int
	// Daemon is a refusal by the cap across every sandbox, not by the sandbox's own.
	Daemon bool
}

func (e *FollowLimitError) Error() string {
	if e.Daemon {
		return fmt.Sprintf("the daemon holds %d log follows open, the most it holds at once (shard daemon --max-log-followers): end one and follow again", e.Limit)
	}

	return fmt.Sprintf("sandbox %s has %d log follows open, the most one sandbox has at once (shard daemon --max-log-followers-per-sandbox): end one and follow again", e.Sandbox, e.Limit)
}

func (e *FollowLimitError) Public() string { return e.Error() }
