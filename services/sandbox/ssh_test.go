package sandbox_test

import (
	"errors"
	"net"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/presmihaylov/shard/services/sandbox"
	"github.com/presmihaylov/shard/services/sshd"
)

// The upgrade's probe answers and the exec's wedges, as runsc state stuck after the 101 would; the client leaving must still end the connection.
func TestAnSSHSessionWhoseExecProbeWedgesEndsWhenItsClientLeaves(t *testing.T) {
	svc, l := newService(t, &recorder{}, running(), func(c *sandbox.Config) { c.ProbeBudget = 200 * time.Millisecond })
	if _, _, err := svc.ReadyForSSH(t.Context(), "sandbox1"); err != nil {
		t.Fatalf("ready for ssh: %v", err)
	}
	gate := make(chan struct{})
	l.provider.statusGate = gate
	t.Cleanup(func() { close(gate) })

	keys, err := sshd.LoadHostKeys(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	lis, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() {
		conn, err := lis.Accept()
		if err := errors.Join(err, lis.Close()); err != nil {
			served <- err

			return
		}
		// What a session reports after its client left is not this test's subject, and a hung one would report after it ended.
		srv := sshd.New(keys, svc, func(string) {})
		served <- srv.Serve(t.Context(), conn, sshd.Options{Sandbox: "sandbox1", Explain: func(err error) string { return err.Error() }})
	}()

	config := &ssh.ClientConfig{User: "root", HostKeyCallback: ssh.FixedHostKey(keys.Ed25519.PublicKey()), HostKeyAlgorithms: []string{ssh.KeyAlgoED25519}, Timeout: 5 * time.Second}
	client, err := ssh.Dial("tcp4", lis.Addr().String(), config)
	if err != nil {
		t.Fatal(err)
	}
	session, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if err := session.Start("true"); err != nil {
		t.Fatalf("start: %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("close the client: %v", err)
	}

	select {
	case <-served:
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after its client left: the exec's probe of a wedged substrate holds the connection")
	}
}

func TestRemoveClosesWhatReadyForSSHHandsOutAndStopDoesNot(t *testing.T) {
	svc, _ := newService(t, &recorder{}, running())
	_, removed, err := svc.ReadyForSSH(t.Context(), "sandbox1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Stop(t.Context(), "sandbox1", sandbox.StopRequest{}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-removed:
		t.Fatal("a stop closed the ssh connections, want only a remove to")
	default:
	}
	if err := svc.Remove(t.Context(), "sandbox1", false); err != nil {
		t.Fatal(err)
	}
	select {
	case <-removed:
	default:
		t.Fatal("a remove left the ssh connections open")
	}
}
