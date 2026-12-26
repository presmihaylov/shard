package sshd

import (
	"errors"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/sandbox"
)

// quits starts a command whose client never reads, then says so as OpenSSH does once `head` has gone.
func quits(t *testing.T, command command) (*fakeSandboxes, chan error) {
	t.Helper()
	fake := &fakeSandboxes{command: command}
	session := session1(t, newHost(t, fake).must(t, "", "a"))
	if _, err := session.StdoutPipe(); err != nil {
		t.Fatal(err)
	}
	if err := session.Start("print"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if _, err := session.SendRequest(unreadRequest, false, nil); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- session.Wait() }()

	return fake, ended
}

func exitOf(t *testing.T, ended chan error) int {
	t.Helper()
	select {
	case err := <-ended:
		if exit, ok := errors.AsType[*ssh.ExitError](err); ok {
			return exit.ExitStatus()
		}
		if err != nil {
			t.Fatalf("the session ended with %v, want an exit status", err)
		}

		return 0
	case <-time.After(2 * stderrGrace):
		t.Fatal("the session never ended")

		return 0
	}
}

func TestACommandThatPrintsOnToNobodyMeetsABrokenPipe(t *testing.T) {
	_, ended := quits(t, func(e *fakeExec, streams sandbox.Streams) models.ExitStatus {
		for {
			if _, err := streams.Stdout.Write(make([]byte, 32<<10)); err != nil {
				return models.ExitStatus{Code: 9}
			}
			select {
			case <-e.signals:
				return models.ExitStatus{Code: 141}
			case <-time.After(time.Millisecond):
			}
		}
	})
	if code := exitOf(t, ended); code != 141 {
		t.Errorf("exit = %d, want 141", code)
	}
}

// OpenSSH's client matches the version against OpenSSH* before it says that nobody reads.
func TestTheVersionStartsAsOpenSSHs(t *testing.T) {
	client := newHost(t, &fakeSandboxes{}).must(t, "", "a")
	if v := string(client.ServerVersion()); !strings.HasPrefix(v, "SSH-2.0-OpenSSH_") {
		t.Errorf("server version = %q, want an OpenSSH one", v)
	}
}

// The rest of a command must run even though nobody reads what it printed first, and its stderr and exit still arrive.
func TestACommandWhoseReaderLeftRunsToItsEnd(t *testing.T) {
	_, ended := quits(t, func(_ *fakeExec, streams sandbox.Streams) models.ExitStatus {
		// Past the client's window, so the write is held up at the time the reader goes.
		if _, err := streams.Stdout.Write(make([]byte, 8<<20)); err != nil {
			return models.ExitStatus{Code: 9}
		}
		if _, err := streams.Stderr.Write([]byte("done")); err != nil {
			return models.ExitStatus{Code: 9}
		}

		return models.ExitStatus{Code: 3}
	})
	if code := exitOf(t, ended); code != 3 {
		t.Errorf("exit = %d, want the command's own 3", code)
	}
}

// OpenSSH promises this right after it opens its one session, and the server may see the promise first.
func TestThePromiseOfNoMoreSessionsSparesTheFirst(t *testing.T) {
	client := newHost(t, &fakeSandboxes{}).must(t, "", "a")
	if _, _, err := client.SendRequest("no-more-sessions@openssh.com", true, nil); err != nil {
		t.Fatalf("promise: %v", err)
	}
	if _, err := client.NewSession(); err != nil {
		t.Fatalf("the first session after the promise: %v", err)
	}
	if _, err := client.NewSession(); err == nil {
		t.Error("a second session opened after the promise")
	}
}
