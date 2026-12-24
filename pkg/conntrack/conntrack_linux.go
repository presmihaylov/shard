//go:build linux

package conntrack

import (
	"context"
	"errors"
	"fmt"
	"net/netip"

	"github.com/mdlayher/netlink"
	"golang.org/x/sys/unix"
)

// The numbers are linux/netfilter/nfnetlink.h and nfnetlink_conntrack.h.
const (
	subsysConntrack = 1
	msgGet          = 1
	msgDelete       = 2
)

// header is the nfnetlink message type of one conntrack verb.
func header(msg uint16) netlink.HeaderType {
	return netlink.HeaderType(subsysConntrack<<8 | msg)
}

// DeleteFrom deletes every IPv4 flow the kernel tracks whose original source is one of sources, so the next packet of each is a new flow.
func DeleteFrom(ctx context.Context, sources []netip.Addr) (err error) {
	if len(sources) == 0 {
		return nil
	}

	conn, err := netlink.Dial(unix.NETLINK_NETFILTER, nil)
	if err != nil {
		return fmt.Errorf("open the conntrack netlink socket: %w", err)
	}
	defer func() {
		if closeErr := conn.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close the conntrack netlink socket: %w", closeErr))
		}
	}()

	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return fmt.Errorf("bound the conntrack netlink socket: %w", err)
		}
	}

	dump, err := conn.Execute(netlink.Message{Header: netlink.Header{Type: header(msgGet), Flags: netlink.Request | netlink.Dump}, Data: family()})
	if err != nil {
		return fmt.Errorf("list the tracked flows: %w", err)
	}
	flows, err := opened(dump, sources)
	if err != nil {
		return err
	}

	for _, f := range flows {
		req, err := deleteRequest(f)
		if err != nil {
			return err
		}
		_, err = conn.Execute(netlink.Message{Header: netlink.Header{Type: header(msgDelete), Flags: netlink.Request | netlink.Acknowledge}, Data: req})
		// A flow that ended between the list and the delete is already gone, which is what the delete asks for.
		if errors.Is(err, unix.ENOENT) {
			continue
		}
		if err != nil {
			return fmt.Errorf("delete a flow from %s: %w", f.source, err)
		}
	}

	return nil
}
