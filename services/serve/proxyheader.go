package serve

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
)

// proxyV2Signature opens every PROXY protocol v2 header.
var proxyV2Signature = []byte("\r\n\r\n\x00\r\nQUIT\n")

// proxyV1Max is the longest v1 header the PROXY protocol allows, its CRLF included.
const proxyV1Max = 107

// errProxyHeader marks bytes from a trusted proxy that are not a PROXY header, as opposed to a read that failed.
var errProxyHeader = errors.New("the connection does not open with a PROXY protocol header")

// readProxyHeader reads one PROXY protocol header, v1 or v2, and answers the client it names. A LOCAL or UNKNOWN
// header names none, and answers false. It reads no byte past the header, so the request head that follows stays whole.
func readProxyHeader(r io.Reader) (netip.AddrPort, bool, error) {
	start := make([]byte, len(proxyV2Signature))
	if _, err := io.ReadFull(r, start); err != nil {
		return netip.AddrPort{}, false, fmt.Errorf("read the PROXY header: %w", err)
	}

	if bytes.Equal(start, proxyV2Signature) {
		return readProxyV2(r)
	}
	if bytes.HasPrefix(start, []byte("PROXY ")) {
		return readProxyV1(r, start)
	}

	return netip.AddrPort{}, false, errProxyHeader
}

// readProxyV1 reads the rest of a text header up to its CRLF, one byte at a time, and parses it.
func readProxyV1(r io.Reader, start []byte) (netip.AddrPort, bool, error) {
	line := append(make([]byte, 0, proxyV1Max), start...)
	one := make([]byte, 1)
	for !bytes.HasSuffix(line, []byte("\r\n")) {
		if len(line) >= proxyV1Max {
			return netip.AddrPort{}, false, fmt.Errorf("%w: the v1 header is longer than %d bytes", errProxyHeader, proxyV1Max)
		}
		if _, err := io.ReadFull(r, one); err != nil {
			return netip.AddrPort{}, false, fmt.Errorf("read the PROXY header: %w", err)
		}
		line = append(line, one[0])
	}
	if bytes.Index(line, []byte("\r\n")) != len(line)-2 {
		return netip.AddrPort{}, false, fmt.Errorf("%w: the v1 header ends before its CRLF", errProxyHeader)
	}

	fields := strings.Split(string(line[:len(line)-2]), " ")
	if fields[1] == "UNKNOWN" {
		return netip.AddrPort{}, false, nil
	}
	if len(fields) != 6 || (fields[1] != "TCP4" && fields[1] != "TCP6") {
		return netip.AddrPort{}, false, fmt.Errorf("%w: %q is not a v1 header", errProxyHeader, line)
	}

	client, err := netip.ParseAddr(fields[2])
	if err != nil || client.Zone() != "" || client.Is4() != (fields[1] == "TCP4") {
		return netip.AddrPort{}, false, fmt.Errorf("%w: %q is not a %s address", errProxyHeader, fields[2], fields[1])
	}
	port, err := strconv.ParseUint(fields[4], 10, 16)
	if err != nil {
		return netip.AddrPort{}, false, fmt.Errorf("%w: %q is not a port", errProxyHeader, fields[4])
	}
	if _, err := strconv.ParseUint(fields[5], 10, 16); err != nil {
		return netip.AddrPort{}, false, fmt.Errorf("%w: %q is not a port", errProxyHeader, fields[5])
	}

	return netip.AddrPortFrom(client.Unmap(), uint16(port)), true, nil
}

// readProxyV2 reads the binary header past its signature: the version and command, the family, the length, and that many bytes.
func readProxyV2(r io.Reader) (netip.AddrPort, bool, error) {
	fixed := make([]byte, 4)
	if _, err := io.ReadFull(r, fixed); err != nil {
		return netip.AddrPort{}, false, fmt.Errorf("read the PROXY header: %w", err)
	}
	if fixed[0]>>4 != 2 {
		return netip.AddrPort{}, false, fmt.Errorf("%w: version %d is not 2", errProxyHeader, fixed[0]>>4)
	}

	rest := make([]byte, binary.BigEndian.Uint16(fixed[2:]))
	if _, err := io.ReadFull(r, rest); err != nil {
		return netip.AddrPort{}, false, fmt.Errorf("read the PROXY header: %w", err)
	}

	switch fixed[0] & 0x0f {
	case 0x0: // LOCAL: the proxy's own connection, such as a health check.
		return netip.AddrPort{}, false, nil
	case 0x1: // PROXY
	default:
		return netip.AddrPort{}, false, fmt.Errorf("%w: command %d is neither LOCAL nor PROXY", errProxyHeader, fixed[0]&0x0f)
	}

	switch fixed[1] >> 4 {
	case 0x1: // AF_INET: source, destination, source port, destination port.
		if len(rest) < 12 {
			return netip.AddrPort{}, false, fmt.Errorf("%w: an IPv4 address block of %d bytes", errProxyHeader, len(rest))
		}

		return netip.AddrPortFrom(netip.AddrFrom4([4]byte(rest[:4])), binary.BigEndian.Uint16(rest[8:10])), true, nil
	case 0x2: // AF_INET6
		if len(rest) < 36 {
			return netip.AddrPort{}, false, fmt.Errorf("%w: an IPv6 address block of %d bytes", errProxyHeader, len(rest))
		}

		return netip.AddrPortFrom(netip.AddrFrom16([16]byte(rest[:16])).Unmap(), binary.BigEndian.Uint16(rest[32:34])), true, nil
	default: // AF_UNSPEC or AF_UNIX name no address the front can count by.
		return netip.AddrPort{}, false, nil
	}
}

// parseTrustedProxies reads each address or CIDR prefix the operator trusts to send a PROXY header.
func parseTrustedProxies(list []string) ([]netip.Prefix, error) {
	trusted := make([]netip.Prefix, 0, len(list))
	for _, item := range list {
		if strings.Contains(item, "/") {
			prefix, err := netip.ParsePrefix(item)
			if err != nil {
				return nil, fmt.Errorf("trusted proxy %q is not an IP address or a CIDR prefix, such as 127.0.0.1 or 10.0.0.0/8: %w", item, err)
			}
			prefix = prefix.Masked()
			// A peer is unmapped before the check, so a prefix inside ::ffff:0:0/96 must be its IPv4 twin to match it.
			if prefix.Addr().Is4In6() && prefix.Bits() >= 96 {
				prefix = netip.PrefixFrom(prefix.Addr().Unmap(), prefix.Bits()-96)
			}
			trusted = append(trusted, prefix)

			continue
		}

		addr, err := netip.ParseAddr(item)
		if err != nil {
			return nil, fmt.Errorf("trusted proxy %q is not an IP address or a CIDR prefix, such as 127.0.0.1 or 10.0.0.0/8: %w", item, err)
		}
		addr = addr.Unmap().WithZone("")
		trusted = append(trusted, netip.PrefixFrom(addr, addr.BitLen()))
	}

	return trusted, nil
}

// trusts reports whether peer is a proxy the operator listed, whose connections must open with a PROXY header.
func (s *Server) trusts(peer netip.Addr) bool {
	peer = peer.WithZone("")
	for _, prefix := range s.trusted {
		if prefix.Contains(peer) {
			return true
		}
	}

	return false
}

// proxied is a trusted proxy's connection, which answers the client its PROXY header named as its remote address.
type proxied struct {
	net.Conn

	client net.Addr
}

func (p proxied) RemoteAddr() net.Addr { return p.client }

// CloseWrite reaches the proxy's connection, which closeWrite would otherwise not find behind the wrapper.
func (p proxied) CloseWrite() error { return closeWrite(p.Conn) }
