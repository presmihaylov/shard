package sshproxy

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net/netip"
	"testing"

	"golang.org/x/crypto/ssh"
)

type asUser struct {
	ssh.ConnMetadata

	name string
}

func (u asUser) User() string { return u.name }

type countingDirector struct{ asked []string }

func (d *countingDirector) Guest(netip.Addr, netip.AddrPort) (string, []string, error) {
	return "sb", nil, nil
}

func (d *countingDirector) Allowed(context.Context, netip.Addr, Login) (bool, error) {
	return true, nil
}

func (d *countingDirector) Authorize(_ context.Context, req Request) (Login, error) {
	d.asked = append(d.asked, req.User)

	return Login{}, &Refusal{Reason: "no"}
}

func newLoginServer(t *testing.T) (*Server, *countingDirector) {
	t.Helper()
	ca, err := LoadCA(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	director := &countingDirector{}
	s, err := New(Config{CA: ca, Director: director, Log: log.New(&bytes.Buffer{}, "", 0)})
	if err != nil {
		t.Fatal(err)
	}

	return s, director
}

// Each return to the first user used to log in again and leave the login before it open.
func TestAConnectionThatChangesItsUserLogsInOnce(t *testing.T) {
	s, director := newLoginServer(t)
	login := s.once(t.Context(), &conn{})
	for _, user := range []string{"deploy", "nobody", "deploy", "nobody", "deploy"} {
		if _, err := login(asUser{name: user}); err == nil {
			t.Errorf("a login as %s went through", user)
		}
	}
	if len(director.asked) != 1 {
		t.Errorf("one connection asked for %v, want one login", director.asked)
	}
}

func TestASourceThatLogsInTooOftenIsRefusedAlone(t *testing.T) {
	s, director := newLoginServer(t)
	flood, other := netip.MustParseAddr("10.0.0.2"), netip.MustParseAddr("10.0.0.3")
	for range loginBurst + 5 {
		if err := s.login(t.Context(), &conn{req: Request{Source: flood}}); err == nil {
			t.Fatal("a refused login went through")
		}
	}
	if got := len(director.asked); got > loginBurst+1 {
		t.Errorf("%d logins of a burst went on, want about %d", got, loginBurst)
	}
	err := s.login(t.Context(), &conn{req: Request{Source: other}})
	if _, ok := errors.AsType[*Refusal](err); !ok {
		t.Errorf("another source's login = %v, want the director's answer", err)
	}
}
