package firecracker_test

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/supervisor"
)

// oldGuestEnv makes the test binary a guest from an earlier release, which answers every request done and replays only that it is ready.
const oldGuestEnv = "FIRECRACKER_FAKE_OLD_GUEST"

// oldGuest serves each host that attaches as a guest from an earlier release does, until a stop.
func oldGuest(dir string) error {
	control, err := net.Listen("unix", filepath.Join(dir, fmt.Sprintf("%d.sock", supervisor.ControlPort)))
	if err != nil {
		return fmt.Errorf("listen for control: %w", err)
	}
	logs, err := net.Listen("unix", filepath.Join(dir, fmt.Sprintf("%d.sock", supervisor.LogsPort)))
	if err != nil {
		return fmt.Errorf("listen for logs: %w", err)
	}
	go holdLogConnections(logs)

	ready := false
	for {
		conn, err := control.Accept()
		if err != nil {
			return fmt.Errorf("accept control: %w", err)
		}
		stopped, err := answerAsOldGuest(conn, &ready)
		if stopped {
			return nil
		}
		// A daemon restart hangs up, and the next one attaches again.
		if !errors.Is(err, io.EOF) {
			return err
		}
	}
}

// holdLogConnections keeps each logs connection the host opens for the life of the guest, so no finalizer closes it.
func holdLogConnections(logs net.Listener) {
	held := make(chan net.Conn, 64)
	for {
		conn, err := logs.Accept()
		// An accept fails only once the guest exits and its listener goes, which ends the hold.
		if err != nil {
			return
		}
		held <- conn
	}
}

// answerAsOldGuest replays the state, answers each request on one host connection, and says whether a stop came.
func answerAsOldGuest(conn net.Conn, ready *bool) (bool, error) {
	if err := supervisor.WriteMessage(conn, supervisor.Message{Kind: supervisor.KindState, Ready: *ready, Logs: supervisor.LogsVersion}); err != nil {
		return false, fmt.Errorf("send the state: %w", err)
	}
	r := bufio.NewReader(conn)
	for {
		var m supervisor.Message
		if err := supervisor.ReadMessage(r, &m); err != nil {
			return false, fmt.Errorf("read a request: %w", err)
		}
		if m.Kind == supervisor.KindSetup {
			*ready = true
		}
		if err := supervisor.WriteMessage(conn, supervisor.Message{Kind: supervisor.KindDone, ID: m.ID}); err != nil {
			return false, fmt.Errorf("answer %s: %w", m.Kind, err)
		}
		if m.Kind == supervisor.KindStop {
			return true, nil
		}
	}
}

// A sandbox whose disk still boots a shard-init from an earlier release starts, and a daemon restart adopts it running.
func TestAGuestFromAnEarlierReleaseStartsAndReattaches(t *testing.T) {
	h := newHarness(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(fakeInitEnv, self)
	t.Setenv(oldGuestEnv, "1")
	spec := h.newSpec(t)
	if err := h.provider.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}

	if err := h.provider.Start(t.Context(), spec.ID); err != nil {
		t.Fatalf("Start on a guest from an earlier release: %v", err)
	}
	running, err := h.provider.Status(t.Context(), spec.ID)
	if err != nil || running.State != models.StateRunning {
		t.Fatalf("Status after the start = %+v, %v, want it running", running, err)
	}
	reopened := h.reopen(t)
	status, err := reopened.Status(t.Context(), spec.ID)
	if err != nil || status.State != models.StateRunning || status.PID != running.PID || status.SupervisorFailed != "" {
		t.Fatalf("Status after a daemon restart = %+v, %v, want the same VM still running", status, err)
	}
	if err := reopened.Stop(t.Context(), spec.ID, stopGrace); err != nil {
		t.Fatalf("Stop after the reattach: %v", err)
	}
}
