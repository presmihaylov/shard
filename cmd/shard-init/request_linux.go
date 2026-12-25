package main

import (
	"errors"
	"fmt"
	"net"
	"os"

	"golang.org/x/sys/unix"
)

// listenRequests takes the socket name before anything forks, so no guest process can hold it first; a name already held fails the boot.
func listenRequests() (net.Listener, error) {
	l, err := net.Listen("unix", requestAddr)
	if err != nil {
		return nil, fmt.Errorf("listen for process requests on %s: %w", requestAddr, err)
	}

	// A guest that spends PID 1's descriptors fails an Accept, which must not end the loop for the life of the sandbox.
	return &retrying{Listener: l}, nil
}

// peerIsHost admits only root the host's exec entered into the sandbox, so no process born in it, root or not, starts or stops one.
func peerIsHost(conn net.Conn) (err error) {
	cred, err := peerCred(conn)
	if err != nil {
		return err
	}
	pin, err := pinCaller(conn, cred.Pid)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, pin.close()) }()

	// Once before the read as well, so a caller already gone is refused as such and not for a status it no longer has.
	if err := pin.running(cred.Pid); err != nil {
		return err
	}
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", cred.Pid))
	if err != nil {
		return fmt.Errorf("read the caller's status: %w", err)
	}
	if err := admit(cred.Uid, cred.Pid, status); err != nil {
		return err
	}

	return pin.running(cred.Pid)
}

// peerCred is the uid and pid the kernel recorded when the caller connected.
func peerCred(conn net.Conn) (*unix.Ucred, error) {
	var cred *unix.Ucred
	err := sockopt(conn, func(fd int) (err error) {
		cred, err = unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("read the caller's credentials: %w", err)
	}

	return cred, nil
}

// pidfd holds the caller as a process, so a pid it frees on exit never stands in for it; noPidfd is a kernel with no pidfd.
type pidfd int

const noPidfd pidfd = -1

// pinCaller takes the pidfd the kernel recorded at connect, else one opened by pid now, which leaves only the time to accept.
func pinCaller(conn net.Conn, pid int32) (pidfd, error) {
	var fd int
	err := sockopt(conn, func(sock int) (err error) {
		fd, err = unix.GetsockoptInt(sock, unix.SOL_SOCKET, unix.SO_PEERPIDFD)
		return err
	})
	if err == nil {
		return pidfd(fd), nil
	}
	// Linux answers EINVAL, or ESRCH on some kernels, for a caller already reaped.
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ESRCH) {
		return noPidfd, fmt.Errorf("caller %d ended before its parent was read", pid)
	}
	// gVisor and Linux before 6.5 keep no pidfd of the peer.
	if !errors.Is(err, unix.ENOPROTOOPT) && !errors.Is(err, unix.ENODATA) {
		return noPidfd, fmt.Errorf("read the caller's pidfd: %w", err)
	}

	fd, err = unix.PidfdOpen(int(pid), 0)
	if errors.Is(err, unix.ESRCH) {
		return noPidfd, fmt.Errorf("caller %d ended before its parent was read", pid)
	}
	// A kernel or a seccomp filter with no pidfd_open leaves the pid unpinned, as it was before pidfds.
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EPERM) {
		return noPidfd, nil
	}
	if err != nil {
		return noPidfd, fmt.Errorf("pin caller %d: %w", pid, err)
	}

	return pidfd(fd), nil
}

// running refuses a pinned caller that exited, since its pid could have passed to another process while PID 1 read it.
func (p pidfd) running(pid int32) error {
	if p == noPidfd {
		return nil
	}
	fds := []unix.PollFd{{Fd: int32(p), Events: unix.POLLIN}} //nolint:gosec // G115: the kernel hands out an fd that fits an int32
	for {
		n, err := unix.Poll(fds, 0)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return fmt.Errorf("check caller %d still runs: %w", pid, err)
		}
		if n > 0 {
			return fmt.Errorf("caller %d ended before its parent was read", pid)
		}

		return nil
	}
}

func (p pidfd) close() error {
	if p == noPidfd {
		return nil
	}
	if err := unix.Close(int(p)); err != nil {
		return fmt.Errorf("close the caller's pidfd: %w", err)
	}

	return nil
}

// sockopt runs get on the socket's descriptor.
func sockopt(conn net.Conn, get func(fd int) error) error {
	unixConn, ok := conn.(*net.UnixConn)
	if !ok {
		return fmt.Errorf("a %T is not a unix socket", conn)
	}
	raw, err := unixConn.SyscallConn()
	if err != nil {
		return fmt.Errorf("reach the socket: %w", err)
	}
	var getErr error
	if err := raw.Control(func(fd uintptr) { getErr = get(int(fd)) }); err != nil {
		return fmt.Errorf("reach the socket: %w", err)
	}

	return getErr
}
