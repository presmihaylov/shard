package sysbox

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/presmihaylov/shard/services/bundle"
)

const (
	// mgrSocket and fsSocket are where sysbox-mgr and sysbox-fs serve their gRPC channels to sysbox-runc.
	mgrSocket = "/run/sysbox/sysmgr.sock"
	fsSocket  = "/run/sysbox/sysfs.sock"

	// mgrUnregister and fsUnregister are the methods sysbox-runc delete calls, as sysbox-ipc's protos name them.
	// Each takes a message whose field 1 is the container id.
	mgrUnregister = "/protobuf.sysboxMgrStateChannel/Unregister"
	fsUnregister  = "/protobuf.sysboxStateChannel/ContainerUnregistration"

	// emptyCtime is ContainerData's field 4, a Timestamp of zero: sysbox-fs refuses a message whose Ctime is nil.
	emptyCtime = "\x22\x00"

	// grpcNotFound is the status sysbox-fs answers for an id it does not hold.
	grpcNotFound = "5"

	// callTimeout bounds one call, which sysbox-mgr and sysbox-fs answer in milliseconds.
	callTimeout = 30 * time.Second

	// redundantRegistration is what sysbox-mgr says to a create of an id it still holds as running.
	redundantRegistration = "redundant container registration"
)

// sockets is where forgetKept reaches sysbox-mgr and sysbox-fs; a test points both at fakes.
type sockets struct{ mgr, fs string }

// heldBySysboxMgr says a create failed because sysbox-mgr kept the registration of a create cut short: the cut came
// after sysbox-runc registered and before it wrote its own state, so no delete reaches it.
func heldBySysboxMgr(err error) bool {
	return err != nil && strings.Contains(err.Error(), redundantRegistration)
}

// createOnce runs create, and after a refusal for a registration sysbox-mgr kept, forgets that one id and creates once more.
func createOnce(create, forget func() error) error {
	err := create()
	if !heldBySysboxMgr(err) {
		return err
	}
	if forgetErr := forget(); forgetErr != nil {
		return errors.Join(err, forgetErr)
	}

	return create()
}

// forgetKept unregisters id from sysbox-mgr and sysbox-fs, as sysbox-runc delete does. sysbox-mgr chowns the layer back
// on unregister by a fixed offset, which would shift a second time a layer Mount already gave back its owners, so the
// layer is hidden while it runs. sysbox-fs holds the id only if the cut came after its own registration.
func forgetKept(ctx context.Context, at sockets, b bundle.Bundle, id string) error {
	err := b.WithLayerHidden(func() error { return unregister(ctx, at.mgr, mgrUnregister, idFrame(id, ""), "") })
	if err != nil {
		return err
	}

	return unregister(ctx, at.fs, fsUnregister, idFrame(id, emptyCtime), grpcNotFound)
}

// unregister sends frame as one gRPC call by hand over HTTP/2, since shard carries no gRPC library: the answer is read
// for its status alone. tolerated is a status that counts as done.
func unregister(ctx context.Context, socket, method string, frame []byte, tolerated string) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()

	// gRPC speaks HTTP/2 without TLS on the socket.
	var protocols http.Protocols
	protocols.SetUnencryptedHTTP2(true)
	client := &http.Client{Transport: &http.Transport{
		Protocols: &protocols,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer

			return d.DialContext(ctx, "unix", socket)
		},
	}}
	defer client.CloseIdleConnections()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://sysbox"+method, bytes.NewReader(frame))
	if err != nil {
		return fmt.Errorf("call %s: %w", method, err)
	}
	req.Header.Set("Content-Type", "application/grpc")
	req.Header.Set("TE", "trailers")

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("call %s: %w", method, err)
	}
	defer resp.Body.Close()

	// The trailers arrive only once the body is read to its end.
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return fmt.Errorf("read the answer to %s: %w", method, err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s answered %s", method, resp.Status)
	}

	// An answer with no body puts the status in the headers instead of the trailers.
	status, message := resp.Trailer.Get("Grpc-Status"), resp.Trailer.Get("Grpc-Message")
	if status == "" {
		status, message = resp.Header.Get("Grpc-Status"), resp.Header.Get("Grpc-Message")
	}
	if status != "0" && (tolerated == "" || status != tolerated) {
		return fmt.Errorf("%s refused: grpc status %q: %s", method, status, message)
	}

	return nil
}

// idFrame is one gRPC message: no compression, its length, then a message with id as its field 1 and rest after it.
func idFrame(id, rest string) []byte {
	msg := binary.AppendUvarint([]byte{0x0a}, uint64(len(id)))
	msg = append(msg, id...)
	msg = append(msg, rest...)

	frame := make([]byte, 5, 5+len(msg))
	binary.BigEndian.PutUint32(frame[1:], uint32(len(msg))) //nolint:gosec // an id is a few dozen bytes

	return append(frame, msg...)
}
