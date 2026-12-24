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
)

// mgrSocket is where sysbox-mgr serves its gRPC channel to sysbox-runc.
const mgrSocket = "/run/sysbox/sysmgr.sock"

// unregisterPath is the one sysbox-mgr method shard calls, as sysbox-ipc's proto names it.
const unregisterPath = "/protobuf.sysboxMgrStateChannel/Unregister"

// mgrTimeout bounds one call to sysbox-mgr, which answers an unregister in milliseconds unless it chowns a layer back.
const mgrTimeout = 30 * time.Second

// redundantRegistration is what sysbox-mgr says to a create of an id it still holds as running.
const redundantRegistration = "redundant container registration"

// heldBySysboxMgr says a create failed because sysbox-mgr kept the registration of a create cut short:
// the cut came after sysbox-runc registered and before it wrote its own state, so no delete reaches it.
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

// unregister tells sysbox-mgr to forget id, as sysbox-runc delete does. It is a gRPC call by hand over
// HTTP/2, since shard carries no gRPC library: the request is one string field and the answer is empty.
func unregister(ctx context.Context, socket, id string) error {
	ctx, cancel := context.WithTimeout(ctx, mgrTimeout)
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

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://sysbox-mgr"+unregisterPath, bytes.NewReader(unregisterFrame(id)))
	if err != nil {
		return fmt.Errorf("ask sysbox-mgr to forget %s: %w", id, err)
	}
	req.Header.Set("Content-Type", "application/grpc")
	req.Header.Set("TE", "trailers")

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("ask sysbox-mgr to forget %s: %w", id, err)
	}
	defer resp.Body.Close()

	// The trailers arrive only once the body is read to its end.
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return fmt.Errorf("read sysbox-mgr's answer on %s: %w", id, err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("sysbox-mgr answered %s on forgetting %s", resp.Status, id)
	}

	// An answer with no body puts the status in the headers instead of the trailers.
	status, message := resp.Trailer.Get("Grpc-Status"), resp.Trailer.Get("Grpc-Message")
	if status == "" {
		status, message = resp.Header.Get("Grpc-Status"), resp.Header.Get("Grpc-Message")
	}
	if status != "0" {
		return fmt.Errorf("sysbox-mgr refused to forget %s: grpc status %q: %s", id, status, message)
	}

	return nil
}

// unregisterFrame is one gRPC message: no compression, its length, then UnregisterReq with id as field 1.
func unregisterFrame(id string) []byte {
	msg := binary.AppendUvarint([]byte{0x0a}, uint64(len(id)))
	msg = append(msg, id...)

	frame := make([]byte, 5, 5+len(msg))
	binary.BigEndian.PutUint32(frame[1:], uint32(len(msg))) //nolint:gosec // an id is a few dozen bytes

	return append(frame, msg...)
}
