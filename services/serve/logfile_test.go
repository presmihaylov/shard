package serve

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/presmihaylov/shard/pkg/lograte"
)

func openTestLog(t *testing.T) (*logFile, string) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "serve.log")
	l, err := openLogFile(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := l.Close(); err != nil {
			t.Error(err)
		}
	})
	l.interval = 0

	return l, path
}

func readLog(t *testing.T, path string) string {
	t.Helper()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	return string(data)
}

// launchd held serve.log open for good, so a newsyslog move left serve writing to the archive.
func TestTheLogReopensOnceNewsyslogMovesIt(t *testing.T) {
	for name, move := range map[string]func(path string) error{
		"moved and recreated": func(path string) error {
			if err := os.Rename(path, path+".0"); err != nil {
				return err
			}
			return os.WriteFile(path, nil, 0o600)
		},
		"moved away": func(path string) error { return os.Rename(path, path+".0") },
	} {
		t.Run(name, func(t *testing.T) {
			l, path := openTestLog(t)
			fmt.Fprintln(l, "before")
			if err := move(path); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintln(l, "after")

			if got := readLog(t, path+".0"); got != "before\n" {
				t.Errorf("the moved log holds %q, want only the line before the move", got)
			}
			if got := readLog(t, path); got != "after\n" {
				t.Errorf("the new log holds %q, want the line after the move", got)
			}
		})
	}
}

func TestTheLogMovesToItsOverflowPastTheCap(t *testing.T) {
	l, path := openTestLog(t)
	l.limit = 10
	fmt.Fprintln(l, "0123456789")
	fmt.Fprintln(l, "next")

	if got := readLog(t, path+logOverflow); got != "0123456789\n" {
		t.Errorf("the overflow holds %q, want the line past the cap", got)
	}
	if got := readLog(t, path); got != "next\n" {
		t.Errorf("the log holds %q after the cap moved it", got)
	}
}

// A flood of bad tokens wrote one line each, with no bound, into a log nothing rotated.
func TestRefusalsFromOneSourceAreBoundInTheLog(t *testing.T) {
	up := fakeDaemon(t)
	env := newTokenEnv(t)
	var out lockedLog
	address := frontWith(t, up.root, env.secret, func(s *Server, listener net.Listener) net.Listener {
		s.log = log.New(&out, "", 0)
		s.refusals = lograte.New(s.log, "serve")

		return listener
	})

	for range 100 {
		resp := ask(t, address, "not-a-token")
		if _, err := io.Copy(io.Discard, resp.Body); err != nil {
			t.Fatal(err)
		}
		if err := resp.Body.Close(); err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("a bad token answered %d, want 401", resp.StatusCode)
		}
	}

	if refused := strings.Count(out.String(), "refused the connection"); refused > 20 {
		t.Errorf("100 refusals from one source wrote %d lines", refused)
	}
	deadline := time.Now().Add(3 * time.Second)
	for !strings.Contains(out.String(), "held back") {
		if time.Now().After(deadline) {
			t.Fatalf("no line counts the refusals held back:\n%s", out.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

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

func TestRunWritesItsLogToTheFileItWasGiven(t *testing.T) {
	path := filepath.Join(t.TempDir(), "serve.log")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := Run(ctx, Config{Listen: "127.0.0.1:0", SigningKeyFile: secretFile(t, testSecret), Root: shortRoot(t), LogPath: path}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := readLog(t, path); !strings.Contains(got, "serve listening on") {
		t.Errorf("the log holds %q, want the line Run starts with", got)
	}
}
