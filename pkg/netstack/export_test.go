package netstack

import (
	"context"
	"fmt"
	"net"
	"net/netip"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/waiter"
)

// A test plays the guest with a second stack, which needs to dial out, and a default route to do it through.
func (s *Stack) defaultRoute(gateway netip.Addr) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// A guest dials out on ephemeral ports, which no listener of its own serves.
	s.open = true
	for id := range s.links {
		s.stack.AddRoute(tcpip.Route{Destination: header.IPv4EmptySubnet, Gateway: tcpip.AddrFrom4(gateway.As4()), NIC: id})
	}
}

func (s *Stack) dialTCP(ctx context.Context, remote netip.AddrPort) (net.Conn, error) {
	conn, err := gonet.DialContextTCP(ctx, s.stack, tcpip.FullAddress{Addr: tcpip.AddrFrom4(remote.Addr().As4()), Port: remote.Port()}, ipv4.ProtocolNumber)
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", remote, err)
	}

	return conn, nil
}

// dialTCPFrom dials from a fixed source port, which other connections to other addresses may hold too, as on Linux.
func (s *Stack) dialTCPFrom(ctx context.Context, port uint16, remote netip.AddrPort) (net.Conn, error) {
	return s.dialTCPWith(ctx, remote, func(ep tcpip.Endpoint) tcpip.Error {
		ep.SocketOptions().SetReusePort(true)

		return ep.Bind(tcpip.FullAddress{Port: port})
	})
}

// dialTCPToReset dials a connection whose Close sends a reset, not a FIN.
func (s *Stack) dialTCPToReset(ctx context.Context, remote netip.AddrPort) (net.Conn, error) {
	return s.dialTCPWith(ctx, remote, func(ep tcpip.Endpoint) tcpip.Error {
		ep.SocketOptions().SetLinger(tcpip.LingerOption{Enabled: true})

		return nil
	})
}

// dialTCPWith dials from an endpoint that prepare sets up first.
func (s *Stack) dialTCPWith(ctx context.Context, remote netip.AddrPort, prepare func(tcpip.Endpoint) tcpip.Error) (net.Conn, error) {
	var wq waiter.Queue
	ep, err := s.stack.NewEndpoint(tcp.ProtocolNumber, ipv4.ProtocolNumber, &wq)
	if err != nil {
		return nil, fmt.Errorf("make an endpoint: %s", err)
	}
	if err := prepare(ep); err != nil {
		ep.Close()

		return nil, fmt.Errorf("prepare the dial of %s: %s", remote, err)
	}

	entry, connected := waiter.NewChannelEntry(waiter.WritableEvents)
	wq.EventRegister(&entry)
	defer wq.EventUnregister(&entry)
	err = ep.Connect(tcpip.FullAddress{Addr: tcpip.AddrFrom4(remote.Addr().As4()), Port: remote.Port()})
	if _, ok := err.(*tcpip.ErrConnectStarted); ok {
		select {
		case <-ctx.Done():
			ep.Close()

			return nil, fmt.Errorf("dial %s: %w", remote, ctx.Err())
		case <-connected:
		}
		err = ep.LastError()
	}
	if err != nil {
		ep.Close()

		return nil, fmt.Errorf("dial %s: %s", remote, err)
	}

	return gonet.NewTCPConn(&wq, ep), nil
}

// connected counts the stack's TCP connections that are not yet fully closed.
func (s *Stack) connected() uint64 { return s.stack.Stats().TCP.CurrentConnected.Value() }

func (s *Stack) dialUDP(remote netip.AddrPort) (net.Conn, error) {
	conn, err := gonet.DialUDP(s.stack, nil, &tcpip.FullAddress{Addr: tcpip.AddrFrom4(remote.Addr().As4()), Port: remote.Port()}, ipv4.ProtocolNumber)
	if err != nil {
		return nil, fmt.Errorf("dial udp %s: %w", remote, err)
	}

	return conn, nil
}

// knows seeds the neighbor a guest would otherwise ARP for, so a test can send IP without the ARP that comes first.
func (s *Stack) knows(addr netip.Addr, mac net.HardwareAddr) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id := range s.links {
		if err := s.stack.AddStaticNeighbor(id, ipv4.ProtocolNumber, tcpip.AddrFrom4(addr.As4()), tcpip.LinkAddress(mac)); err != nil {
			return fmt.Errorf("add the neighbor: %s", err)
		}
	}

	return nil
}
