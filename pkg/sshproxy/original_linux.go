package sshproxy

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"

	"golang.org/x/sys/unix"
)

// Redirected hands on connections the host's NAT turned to ln, each with the address the guest dialed as its local one.
func Redirected(ln net.Listener) net.Listener { return redirected{ln} }

type redirected struct{ net.Listener }

func (ln redirected) Accept() (net.Conn, error) {
	for {
		c, err := ln.Listener.Accept()
		if err != nil {
			return nil, err
		}
		dialed, err := original(c)
		if err == nil {
			return dialedConn{Conn: c, dialed: dialed}, nil
		}
		// A connection that ended while it waited has no entry left to read, and one no rule turned here never had one.
		if err := c.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			return nil, fmt.Errorf("close a connection with no original address: %w", err)
		}
	}
}

type dialedConn struct {
	net.Conn
	dialed net.Addr
}

func (c dialedConn) LocalAddr() net.Addr { return c.dialed }

// NetConn is the connection itself, for a caller that closes one side of it.
func (c dialedConn) NetConn() net.Conn { return c.Conn }

// original reads what the connection's first packet was for, which conntrack keeps.
func original(c net.Conn) (net.Addr, error) {
	tcp, ok := c.(*net.TCPConn)
	if !ok {
		return nil, fmt.Errorf("%T has no original address", c)
	}
	raw, err := tcp.SyscallConn()
	if err != nil {
		return nil, err
	}

	var sockaddr *unix.IPv6Mreq
	var optErr error
	// The option answers a 16 byte sockaddr_in, and this getter is the one of that size.
	if err := raw.Control(func(fd uintptr) {
		sockaddr, optErr = unix.GetsockoptIPv6Mreq(int(fd), unix.IPPROTO_IP, unix.SO_ORIGINAL_DST) //nolint:gosec // a descriptor
	}); err != nil {
		return nil, err
	}
	if optErr != nil {
		return nil, fmt.Errorf("read the original address: %w", optErr)
	}

	b := sockaddr.Multiaddr
	port := binary.BigEndian.Uint16(b[2:4])

	return net.TCPAddrFromAddrPort(netip.AddrPortFrom(netip.AddrFrom4([4]byte(b[4:8])), port)), nil
}
