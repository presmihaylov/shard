package sysbox_test

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/presmihaylov/shard/services/provider/sysbox"
)

// errKept is the refusal sysbox-mgr gives a create of an id it still holds.
var errKept = errors.New(`sysbox-runc create s1: exit status 1: level=error msg="failed to register with sysbox-mgr: rpc error: code = Unknown desc = redundant container registration for container s1"`)

func TestACreateRefusedForAKeptRegistrationForgetsItAndCreatesAgain(t *testing.T) {
	creates, forgets := 0, 0
	create := func() error {
		creates++
		if creates == 1 {
			return errKept
		}

		return nil
	}

	if err := sysbox.CreateOnce(create, func() error { forgets++; return nil }); err != nil {
		t.Fatalf("create: %v", err)
	}
	if creates != 2 || forgets != 1 {
		t.Errorf("made %d creates and %d forgets, want 2 and 1", creates, forgets)
	}
}

func TestACreateThatFailsForAnotherReasonIsNotTriedAgain(t *testing.T) {
	creates, forgets := 0, 0
	refused := errors.New("sysbox-runc create s1: exit status 1: no such image")

	err := sysbox.CreateOnce(func() error { creates++; return refused }, func() error { forgets++; return nil })

	if !errors.Is(err, refused) || creates != 1 || forgets != 0 {
		t.Errorf("got %v after %d creates and %d forgets, want the refusal after 1 and 0", err, creates, forgets)
	}
}

func TestACreateIsTriedAgainOnlyOnce(t *testing.T) {
	creates := 0

	err := sysbox.CreateOnce(func() error { creates++; return errKept }, func() error { return nil })

	if !errors.Is(err, errKept) || creates != 2 {
		t.Errorf("got %v after %d creates, want the refusal after 2", err, creates)
	}
}

func TestAFailedForgetKeepsTheRefusal(t *testing.T) {
	gone := errors.New("dial unix /run/sysbox/sysmgr.sock: connect: no such file or directory")

	err := sysbox.CreateOnce(func() error { return errKept }, func() error { return gone })

	if !errors.Is(err, errKept) || !errors.Is(err, gone) {
		t.Errorf("got %v, want both the refusal and why the forget failed", err)
	}
}

// fakeSysbox serves a sysbox daemon's gRPC channel on a unix socket and answers every call with status and message.
func fakeSysbox(t *testing.T, status, message string, got *string) string {
	t.Helper()

	// t.TempDir is too long a path for a unix socket on macOS.
	dir, err := os.MkdirTemp("", "mgr") //nolint:usetesting // see above
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get("Content-Type") == "application/grpc" {
			*got = r.URL.Path + " " + decodeID(body)
		}
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Trailer", "Grpc-Status, Grpc-Message")
		w.WriteHeader(http.StatusOK)
		w.Write(make([]byte, 5))
		w.Header().Set("Grpc-Status", status)
		w.Header().Set("Grpc-Message", message)
	})
	var protocols http.Protocols
	protocols.SetUnencryptedHTTP2(true)
	server := &http.Server{Handler: handler, Protocols: &protocols}
	go server.Serve(listener)
	t.Cleanup(func() { server.Close() })

	return socket
}

// decodeID reads the id out of one gRPC frame whose message holds it as field 1, with any fields after it in hex.
func decodeID(frame []byte) string {
	if len(frame) < 7 || frame[0] != 0 || int(binary.BigEndian.Uint32(frame[1:5])) != len(frame)-5 || frame[5] != 0x0a {
		return "a malformed frame"
	}
	n, size := binary.Uvarint(frame[6:])
	end := 6 + size + int(n)
	if size <= 0 || end > len(frame) {
		return "a malformed id"
	}
	if end == len(frame) {
		return string(frame[6+size:])
	}

	return fmt.Sprintf("%s +%x", frame[6+size:end], frame[end:])
}

func TestUnregisterAsksSysboxMgrToForgetOneID(t *testing.T) {
	var got string
	socket := fakeSysbox(t, "0", "", &got)

	if err := sysbox.Unregister(t.Context(), socket, sysbox.MgrUnregister, "shard-93-17", ""); err != nil {
		t.Fatalf("unregister: %v", err)
	}
	if want := sysbox.MgrUnregister + " shard-93-17"; got != want {
		t.Errorf("sysbox-mgr got %q, want %q", got, want)
	}
}

func TestUnregisterNamesWhatSysboxMgrRefused(t *testing.T) {
	var got string
	socket := fakeSysbox(t, "2", "can't unregister container s1; not found in container table", &got)

	err := sysbox.Unregister(t.Context(), socket, sysbox.MgrUnregister, "s1", "")

	if err == nil || !strings.Contains(err.Error(), "not found in container table") {
		t.Errorf("unregister returned %v, want sysbox-mgr's refusal named", err)
	}
}

// sysbox-fs holds an id only once sysbox-runc got that far, so its not found is a forget already done.
func TestUnregisterTakesTheToleratedStatusAsDone(t *testing.T) {
	var got string
	socket := fakeSysbox(t, "5", "Container s1 not found", &got)

	if err := sysbox.Unregister(t.Context(), socket, sysbox.FsUnregister, "s1", "5"); err != nil {
		t.Errorf("unregister returned %v, want sysbox-fs's not found taken as done", err)
	}
	// sysbox-fs refuses a ContainerData whose Ctime, field 4, is missing.
	if want := sysbox.FsUnregister + " s1 +2200"; got != want {
		t.Errorf("sysbox-fs got %q, want %q", got, want)
	}
}
