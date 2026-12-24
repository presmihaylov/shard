package vz

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/presmihaylov/shard/pkg/logfile"
	"github.com/presmihaylov/shard/pkg/peercred"
	"github.com/presmihaylov/shard/pkg/pidpin"
)

// Client speaks to one shim over its socket. It holds no connection between verbs, so a daemon restart loses nothing.
type Client struct {
	socket string
	// Zero means callTimeout; a test shortens it.
	timeout time.Duration
}

// Info is what every verb reports back: the VM's state, the shim's pid and the identifier a restore must reuse.
type Info struct {
	State     State
	PID       int
	MachineID string
}

// The shim answers on its socket once the VM is up; a boot that takes longer than this is a failure to report.
const startTimeout = 30 * time.Second

// Every verb, dial to reply, is bounded, so a shim that accepts and never answers cannot hold the daemon.
const callTimeout = 30 * time.Second

// Start launches one shim, detached in its own process group, and returns once its socket answers.
// The shim's stdout and stderr go to cfg.Console's sibling shim.log, so a start that dies has its reason on disk.
func Start(ctx context.Context, shim string, cfg Config) (*Client, Info, error) {
	encoded, err := json.Marshal(cfg)
	if err != nil {
		return nil, Info{}, fmt.Errorf("marshal the shim config: %w", err)
	}

	logPath := strings.TrimSuffix(cfg.Console, ".log") + ".shim.log"
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, Info{}, fmt.Errorf("open the shim log: %w", err)
	}
	defer logFile.Close()

	// The shim outlives this process on purpose: its own group keeps a signal to the daemon off it.
	cmd := exec.Command(shim, "-config", string(encoded))
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, Info{}, fmt.Errorf("start the shim: %w", err)
	}

	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	client := &Client{socket: cfg.Socket}
	deadline := time.After(startTimeout)
	for {
		info, err := client.State(ctx)
		if err == nil && info.PID != cmd.Process.Pid {
			return nil, Info{}, errors.Join(fmt.Errorf("%w: pid %d answers on %s", ErrSocketInUse, info.PID, cfg.Socket), client.end(cmd))
		}
		if err == nil {
			return client, info, nil
		}

		select {
		case <-ctx.Done():
			return nil, Info{}, errors.Join(ctx.Err(), client.end(cmd))
		case waitErr := <-exited:
			return nil, Info{}, shimExitError(waitErr, logPath)
		case <-deadline:
			return nil, Info{}, errors.Join(fmt.Errorf("the shim socket did not answer within %s: %s", startTimeout, tail(logPath)), client.end(cmd))
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// shimExitError is a shim that ended before its socket answered, with its log's tail; a restore denied comes back as ErrRestoreDenied.
func shimExitError(waitErr error, logPath string) error {
	err := fmt.Errorf("the shim exited before its socket answered (%w): %s", waitErr, tail(logPath))
	exit, ok := errors.AsType[*exec.ExitError](waitErr)
	if !ok || exit.ExitCode() != restoreDeniedExit {
		return err
	}

	return fmt.Errorf("%w: %w", ErrRestoreDenied, err)
}

// Open names the shim on a socket and asks it nothing, so a stop can still kill one that never answers.
func Open(socket string) *Client { return &Client{socket: socket} }

// Adopt takes a shim that is already running, by its socket, and proves it answers by ctx's deadline.
func Adopt(ctx context.Context, socket string) (*Client, Info, error) {
	client := Open(socket)
	info, err := client.State(ctx)
	if err != nil {
		return nil, Info{}, fmt.Errorf("adopt the shim on %s: %w", socket, err)
	}

	return client, info, nil
}

// State and Stop end by ctx's deadline when it comes before callTimeout, so a stop that must end on time is not held by the shim.
func (c *Client) State(ctx context.Context) (Info, error) { return c.call(ctx, request{Verb: "state"}) }
func (c *Client) Stop(ctx context.Context) (Info, error)  { return c.call(ctx, request{Verb: "stop"}) }

// Await asks the state on one connection and waits until the shim answers or ctx ends, so a frozen shim's socket queue takes no second request.
func (c *Client) Await(ctx context.Context) (Info, error) {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", c.socket)
	if err != nil {
		return Info{}, fmt.Errorf("state: dial the shim: %w", err)
	}
	var reply response
	done := make(chan error, 1)
	go func() {
		err := writeFrame(conn, request{Verb: "state"})
		if err == nil {
			err = readFrame(conn, &reply)
		}
		done <- err
	}()
	select {
	case err = <-done:
	case <-ctx.Done():
		// The close ends the read, so the exchange is over before this returns.
		closeErr := conn.Close()
		<-done

		return Info{}, errors.Join(fmt.Errorf("state: %w", ctx.Err()), closeErr)
	}
	if err == nil {
		err = reply.err()
	}
	if err != nil {
		return Info{}, errors.Join(fmt.Errorf("state: %w", err), conn.Close())
	}
	if err := conn.Close(); err != nil {
		return Info{}, fmt.Errorf("close the shim socket: %w", err)
	}

	return Info{State: reply.State, PID: reply.PID, MachineID: reply.MachineID}, nil
}

func (c *Client) Pause() (Info, error)  { return c.call(context.Background(), request{Verb: "pause"}) }
func (c *Client) Resume() (Info, error) { return c.call(context.Background(), request{Verb: "resume"}) }
func (c *Client) Save(path string) (Info, error) {
	return c.call(context.Background(), request{Verb: "save", Path: path})
}

// PID is the shim's pid as the kernel attests it at the dial, which a shim too frozen to answer still gives.
func (c *Client) PID() (int, error) {
	conn, pid, err := c.peer()
	if err != nil {
		return 0, err
	}
	if err := conn.Close(); err != nil {
		return 0, fmt.Errorf("close the shim socket: %w", err)
	}

	return pid, nil
}

// peer dials the shim and names the process behind the connection, which the caller closes.
func (c *Client) peer() (net.Conn, int, error) {
	timeout := c.timeout
	if timeout == 0 {
		timeout = callTimeout
	}
	conn, err := net.DialTimeout("unix", c.socket, timeout)
	if err != nil {
		return nil, 0, fmt.Errorf("dial the shim: %w", err)
	}
	pid, err := peercred.PID(conn)
	if err != nil {
		return nil, 0, errors.Join(fmt.Errorf("read the peer of the shim socket: %w", err), conn.Close())
	}
	// Neither 0 nor 1 is a shim, and a signal to either reaches this process's own group or every process it may signal.
	if pid <= 1 {
		return nil, 0, errors.Join(fmt.Errorf("the shim socket names pid %d", pid), conn.Close())
	}

	return conn, pid, nil
}

// ErrUnproven is a shim socket that named one pid at the pin and another, or none, after it, so no signal went out.
var ErrUnproven = errors.New("the shim socket does not prove the pinned pid")

// Kill ends the shim behind its socket through a pin taken while its first dial is open, once a second dial names the same pid: a shim too frozen to answer still owns its socket (SHARD-349).
func (c *Client) Kill() error {
	conn, pid, err := c.peer()
	if err != nil {
		return fmt.Errorf("kill: %w", err)
	}
	if err := c.killPinned(pid); err != nil {
		return errors.Join(fmt.Errorf("kill: %w", err), conn.Close())
	}
	if err := conn.Close(); err != nil {
		return fmt.Errorf("kill: close the shim socket: %w", err)
	}

	return nil
}

// killPinned pins pid and signals through the pin only when a dial after the pin names pid too.
func (c *Client) killPinned(pid int) error {
	pin, err := pidpin.Open(pid)
	if errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("%w: pid %d is gone", ErrUnproven, pid)
	}
	if err != nil {
		return err
	}
	again, err := c.PID()
	if err == nil && again != pid {
		err = fmt.Errorf("%w: the socket named pid %d, then %d", ErrUnproven, pid, again)
	}
	if err == nil {
		err = pin.Kill()
	}
	if err != nil {
		return errors.Join(err, pin.Close())
	}

	return pin.Close()
}

// Connect opens one vsock connection to a guest port within ctx; the returned stream is that connection.
func (c *Client) Connect(ctx context.Context, port uint32) (net.Conn, error) {
	conn, _, err := c.send(ctx, request{Verb: "connect", Port: port})
	if err != nil {
		return nil, err
	}

	return conn, nil
}

// Network takes the host end of the VM's frames socket: one datagram is one Ethernet frame, both ways.
func (c *Client) Network() (*os.File, error) {
	timeout := c.timeout
	if timeout == 0 {
		timeout = callTimeout
	}
	conn, err := net.DialTimeout("unix", c.socket, timeout)
	if err != nil {
		return nil, fmt.Errorf("dial the shim: %w", err)
	}
	defer conn.Close()

	unixConn, ok := conn.(*net.UnixConn)
	if !ok {
		return nil, fmt.Errorf("a file rides on a unix socket only, not %T", conn)
	}
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return nil, fmt.Errorf("network: %w", err)
	}
	if err := writeFrame(conn, request{Verb: "network"}); err != nil {
		return nil, fmt.Errorf("network: %w", err)
	}

	reply, file, err := readFrameWithFile(unixConn)
	if err != nil {
		return nil, fmt.Errorf("network: %w", err)
	}
	if err := reply.err(); err != nil {
		return nil, errors.Join(fmt.Errorf("network: %w", err), closeIfAny(file))
	}
	if file == nil {
		return nil, errors.New("network: the shim sent no file with its reply")
	}

	return file, nil
}

// readFrameWithFile reads one reply frame and the descriptor riding on its first bytes, non-blocking so a close ends a read.
func readFrameWithFile(conn *net.UnixConn) (response, *os.File, error) {
	buf := make([]byte, 4+maxFrame)
	oob := make([]byte, syscall.CmsgSpace(4))
	n, oobn, _, _, err := conn.ReadMsgUnix(buf, oob)
	if err != nil {
		return response{}, nil, fmt.Errorf("read the frame with the file: %w", err)
	}

	var file *os.File
	if oobn > 0 {
		fd, err := fdOf(oob[:oobn])
		if err != nil {
			return response{}, nil, err
		}
		if err := syscall.SetNonblock(fd, true); err != nil {
			return response{}, nil, fmt.Errorf("set the frames socket non-blocking: %w", err)
		}
		file = os.NewFile(uintptr(fd), "vmnet-host") //nolint:gosec // fd came in over SCM_RIGHTS and is ours now
	}

	// A stream may split the frame; the rest follows on the same connection, with nothing riding on it.
	var reply response
	if err := readFrame(io.MultiReader(bytes.NewReader(buf[:n]), conn), &reply); err != nil {
		return response{}, nil, errors.Join(err, closeIfAny(file))
	}

	return reply, file, nil
}

func fdOf(oob []byte) (int, error) {
	msgs, err := syscall.ParseSocketControlMessage(oob)
	if err != nil {
		return 0, fmt.Errorf("parse the control message: %w", err)
	}
	if len(msgs) != 1 {
		return 0, fmt.Errorf("%d control messages, want one", len(msgs))
	}
	fds, err := syscall.ParseUnixRights(&msgs[0])
	if err != nil {
		return 0, fmt.Errorf("parse the rights: %w", err)
	}
	if len(fds) != 1 {
		return 0, fmt.Errorf("%d descriptors, want one", len(fds))
	}

	return fds[0], nil
}

func closeIfAny(file *os.File) error {
	if file == nil {
		return nil
	}

	return file.Close()
}

func (c *Client) call(ctx context.Context, req request) (Info, error) {
	conn, info, err := c.send(ctx, req)
	if err != nil {
		return Info{}, err
	}
	if err := conn.Close(); err != nil {
		return Info{}, fmt.Errorf("close the shim socket: %w", err)
	}

	return info, nil
}

func (c *Client) send(ctx context.Context, req request) (net.Conn, Info, error) {
	timeout := c.timeout
	if timeout == 0 {
		timeout = callTimeout
	}
	deadline := time.Now().Add(timeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	dialer := net.Dialer{Deadline: deadline}
	conn, err := dialer.DialContext(ctx, "unix", c.socket)
	if err != nil {
		return nil, Info{}, fmt.Errorf("dial the shim: %w", err)
	}

	var reply response
	err = conn.SetDeadline(deadline)
	// A cancel cuts the handshake short; stop disarms it before a stream goes back, so it never cuts one.
	cancelled := make(chan error, 1)
	stop := context.AfterFunc(ctx, func() { cancelled <- conn.SetDeadline(time.Now()) })
	if err == nil {
		err = writeFrame(conn, req)
	}
	if err == nil {
		err = readFrame(conn, &reply)
	}
	if !stop() {
		err = errors.Join(err, ctx.Err(), <-cancelled)
	}
	if err == nil {
		err = reply.err()
	}
	if err == nil {
		// A connect stream lives as long as the guest side; the deadline covered the handshake only.
		err = conn.SetDeadline(time.Time{})
	}
	if err != nil {
		return nil, Info{}, errors.Join(fmt.Errorf("%s: %w", req.Verb, err), conn.Close())
	}

	return conn, Info{State: reply.State, PID: reply.PID, MachineID: reply.MachineID}, nil
}

// end kills a shim that never answered, so a failed start leaves no VM behind.
func (c *Client) end(cmd *exec.Cmd) error {
	if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("kill the shim that did not answer: %w", err)
	}

	return nil
}

// tailBytes is as much of the shim log as a failed start's message reads, from its end.
const tailBytes = 4 << 10

// tail is the last of the shim log, for an error message that says why a start failed.
func tail(path string) string {
	b, err := logfile.Tail(path, tailBytes)
	if err != nil {
		return err.Error()
	}

	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) > 5 {
		lines = lines[len(lines)-5:]
	}

	return strings.Join(lines, " | ")
}
