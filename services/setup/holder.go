package setup

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

var (
	// holderWait bounds the wait for the front to accept, since a connection names no process until one accepts it.
	holderWait = 5 * time.Second
	holderPoll = 100 * time.Millisecond
)

// holder answers the uid of the process at the server end of the TCP connection from client to server; found is false while none shows.
var holder = connHolder

func connHolder(ctx context.Context, h Host, server, client netip.AddrPort) (uid int, found bool, err error) {
	if h.OS == "darwin" {
		return lsofHolder(ctx, h, server, client)
	}

	return procHolder(rooted(h, "/proc/net"), server, client)
}

// procHolder reads the kernel's socket tables, where a connection shows the uid of the process that accepted it.
func procHolder(dir string, server, client netip.AddrPort) (int, bool, error) {
	for _, name := range []string{"tcp", "tcp6"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		// A kernel booted without IPv6 has no tcp6.
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return 0, false, fmt.Errorf("read the socket table: %w", err)
		}
		uid, found, err := procRow(data, server, client)
		if err != nil || found {
			return uid, found, err
		}
	}

	return 0, false, nil
}

// procRow finds the row whose local end is server and remote end is client, and answers its uid once a process holds it.
func procRow(table []byte, server, client netip.AddrPort) (int, bool, error) {
	lines := strings.Split(strings.TrimSpace(string(table)), "\n")
	for _, line := range lines[1:] {
		f := strings.Fields(line)
		if len(f) < 10 {
			return 0, false, fmt.Errorf("the socket table has a short row %q", line)
		}
		local, err := procAddr(f[1])
		if err != nil {
			return 0, false, err
		}
		remote, err := procAddr(f[2])
		if err != nil {
			return 0, false, err
		}
		// Until accept the row has no inode and reads uid 0, whoever listens.
		if local != server || remote != client || f[9] == "0" {
			continue
		}
		uid, err := strconv.Atoi(f[7])
		if err != nil {
			return 0, false, fmt.Errorf("read the uid of the socket at %s: %w", server, err)
		}

		return uid, true, nil
	}

	return 0, false, nil
}

// procAddr reads an address as the kernel prints it: each 32-bit word of the IP in host byte order, then the port, all in hex.
func procAddr(s string) (netip.AddrPort, error) {
	ip, port, found := strings.Cut(s, ":")
	raw, err := hex.DecodeString(ip)
	if !found || err != nil || len(raw)%4 != 0 {
		return netip.AddrPort{}, fmt.Errorf("the socket table has an address %q that does not parse", s)
	}
	for i := 0; i < len(raw); i += 4 {
		binary.NativeEndian.PutUint32(raw[i:], binary.BigEndian.Uint32(raw[i:]))
	}
	addr, ok := netip.AddrFromSlice(raw)
	p, err := strconv.ParseUint(port, 16, 16)
	if !ok || err != nil {
		return netip.AddrPort{}, fmt.Errorf("the socket table has an address %q that does not parse", s)
	}

	return netip.AddrPortFrom(addr.Unmap(), uint16(p)), nil
}

// lsofHolder asks lsof, as root so that every user's processes show, since a Mac has no socket table to read.
func lsofHolder(ctx context.Context, h Host, server, client netip.AddrPort) (int, bool, error) {
	out, err := privileged(ctx, h, "lsof", "-nP", fmt.Sprintf("-iTCP:%d", server.Port()), "-Fun")
	// lsof exits 1 when no open file matches, which is a connection nothing has accepted yet.
	if exit, ok := errors.AsType[*exec.ExitError](err); err != nil && (!ok || exit.ExitCode() != 1) {
		return 0, false, err
	}

	return lsofRow(out, server.String()+"->"+client.String())
}

// lsofRow finds the file named name in lsof -F output, and answers the uid of the process it is listed under.
func lsofRow(out []byte, name string) (int, bool, error) {
	var uid string
	for line := range bytes.Lines(out) {
		field := strings.TrimRight(string(line), "\n")
		switch {
		case strings.HasPrefix(field, "p"):
			uid = ""
		case strings.HasPrefix(field, "u"):
			uid = field[1:]
		case field == "n"+name:
			n, err := strconv.Atoi(uid)
			if err != nil {
				return 0, false, fmt.Errorf("read the uid lsof gives %s: %w", name, err)
			}
			return n, true, nil
		}
	}

	return 0, false, nil
}
