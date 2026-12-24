//go:build darwin && cgo

package vz

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Code-Hex/vz/v3"

	"github.com/presmihaylov/shard/pkg/logfile"
)

// VM wraps one framework VM. The device assembly follows hypeman's cmd/vz-shim/vm.go (8331138c), see NOTICE.
type VM struct {
	vm      *vz.VirtualMachine
	id      string
	netHost *os.File
	// The framework keeps the descriptors, not the files, so these stay referenced or a finalizer closes a live device.
	files []*os.File

	// panicked closes when the guest console prints the kernel panic banner, which VZ reports through no state change (SHARD-641).
	panicked  chan struct{}
	panicOnce sync.Once
	// teeDone closes when the console drain ends, so Close can surface the first console-log write error teeErr holds.
	teeDone chan struct{}
	teeMu   sync.Mutex
	teeErr  error
}

// teeDrainGrace bounds the wait for the console drain to end after Close shuts the pipe, so a wedged drain cannot hang the shim's exit.
const teeDrainGrace = 2 * time.Second

// Close releases the files behind the devices, once the VM is gone.
func (m *VM) Close() error {
	var errs []error
	for _, f := range m.files {
		if err := f.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close %s: %w", f.Name(), err))
		}
	}

	// Closing the pipe write end above ends the drain; wait for it so a console-log write error reaches the caller.
	if m.teeDone != nil {
		select {
		case <-m.teeDone:
		case <-time.After(teeDrainGrace):
		}
		m.teeMu.Lock()
		if m.teeErr != nil {
			errs = append(errs, m.teeErr)
		}
		m.teeMu.Unlock()
	}

	return errors.Join(errs...)
}

// NewMachine builds the VM from cfg and validates it; nothing starts until Boot.
func NewMachine(cfg *Config) (_ *VM, err error) {
	if err := CheckCPUs(cfg.CPUs, cpuRange()); err != nil {
		return nil, err
	}
	if err := CheckMemory(cfg.Memory, memoryRange()); err != nil {
		return nil, err
	}

	loader, err := vz.NewLinuxBootLoader(cfg.Kernel, vz.WithCommandLine(cfg.Cmdline), vz.WithInitrd(cfg.Initrd))
	if err != nil {
		return nil, fmt.Errorf("boot loader: %w", err)
	}
	vmc, err := vz.NewVirtualMachineConfiguration(loader, cpus(cfg.CPUs), cfg.Memory)
	if err != nil {
		return nil, fmt.Errorf("vm configuration: %w", err)
	}

	m := &VM{}
	if err := m.platform(vmc, cfg); err != nil {
		return nil, err
	}
	if err := m.console(vmc, cfg.Console, cfg.ConsoleMax); err != nil {
		return nil, err
	}
	// console started the drain and holds the pipe; any later setup failure must close the VM so the drain ends and the files release.
	defer func() {
		if err != nil {
			err = errors.Join(err, m.Close())
		}
	}()
	if err := disk(vmc, cfg.Disk); err != nil {
		return nil, err
	}
	if cfg.Network {
		if err := m.network(vmc); err != nil {
			return nil, err
		}
	}

	entropy, err := vz.NewVirtioEntropyDeviceConfiguration()
	if err != nil {
		return nil, fmt.Errorf("entropy device: %w", err)
	}
	vmc.SetEntropyDevicesVirtualMachineConfiguration([]*vz.VirtioEntropyDeviceConfiguration{entropy})

	vsock, err := vz.NewVirtioSocketDeviceConfiguration()
	if err != nil {
		return nil, fmt.Errorf("vsock device: %w", err)
	}
	vmc.SetSocketDevicesVirtualMachineConfiguration([]vz.SocketDeviceConfiguration{vsock})

	if ok, err := vmc.Validate(); !ok || err != nil {
		return nil, fmt.Errorf("vm configuration is invalid: %w", err)
	}
	if cfg.Restore != "" {
		if err := checkSaveRestore(vmc); err != nil {
			return nil, err
		}
	}

	m.vm, err = vz.NewVirtualMachine(vmc)
	if err != nil {
		return nil, fmt.Errorf("virtual machine: %w", err)
	}

	return m, nil
}

// Boot cold-starts the VM, or restores cfg.Restore over it and resumes.
func (m *VM) Boot(cfg *Config) error {
	if cfg.Restore == "" {
		if err := m.vm.Start(); err != nil {
			return fmt.Errorf("start the vm: %w", err)
		}

		return nil
	}

	if err := restore(m.vm, cfg.Restore); err != nil {
		if deniedRestore(err) {
			return fmt.Errorf("restore %s: %w: %w", cfg.Restore, ErrRestoreDenied, err)
		}

		return fmt.Errorf("restore %s: %w", cfg.Restore, err)
	}
	if err := m.vm.Resume(); err != nil {
		return fmt.Errorf("resume the restored vm: %w", err)
	}

	return nil
}

// deniedRestore is the framework's restore error with permission denied; the same code with invalid argument is a fresh machine identifier (spike item 8).
func deniedRestore(err error) bool {
	nserr, ok := errors.AsType[*vz.NSError](err)
	if !ok || nserr.Domain != "VZErrorDomain" || nserr.Code != int(vz.ErrorRestore) {
		return false
	}

	return strings.Contains(strings.ToLower(nserr.LocalizedDescription+" "+nserr.UserInfo), "permission denied")
}

// Changed delivers every state change, so the shim can end when the VM does.
func (m *VM) Changed() <-chan vz.VirtualMachineState { return m.vm.StateChangedNotify() }

func (m *VM) State() State {
	return states[m.vm.State()]
}

func (m *VM) MachineID() string { return m.id }

func (m *VM) Pause() error {
	if err := m.vm.Pause(); err != nil {
		return fmt.Errorf("pause the vm: %w", err)
	}

	return nil
}

func (m *VM) Resume() error {
	if err := m.vm.Resume(); err != nil {
		return fmt.Errorf("resume the vm: %w", err)
	}

	return nil
}

func (m *VM) Save(path string) error {
	if err := save(m.vm, path); err != nil {
		return fmt.Errorf("save the vm state to %s: %w", path, err)
	}

	return nil
}

func (m *VM) Stop() error {
	if err := m.vm.Stop(); err != nil {
		return fmt.Errorf("stop the vm: %w", err)
	}

	return nil
}

// A guest that listens answers a connect at once; one that does not never calls back, since the framework "does nothing" for it.
const connectTimeout = 5 * time.Second

func (m *VM) Connect(port uint32) (net.Conn, error) {
	return awaitConnect(port, connectTimeout, func(fn func(net.Conn, error)) func() {
		return m.vm.SocketDevices()[0].ConnectHandler(port, func(conn *vz.VirtioSocketConnection, err error) {
			// The explicit nil branch keeps a non-nil net.Conn from wrapping a nil *VirtioSocketConnection.
			if conn == nil {
				fn(nil, err)

				return
			}
			fn(conn, err)
		})
	})
}

// awaitConnect hands the first answer to the caller; one that lands after the timeout is closed, so no goroutine waits on it and no connection leaks (SHARD-619).
func awaitConnect(port uint32, timeout time.Duration, start func(fn func(net.Conn, error)) func()) (net.Conn, error) {
	type result struct {
		conn net.Conn
		err  error
	}
	// Buffered so a callback that fires before this goroutine waits still lands its answer, instead of being dropped and the healthy connection closed (SHARD-619).
	done := make(chan result, 1)
	var mu sync.Mutex
	abandoned := false
	// cancel reclaims the dial's registry slot, so a guest that never answers leaks nothing and a late callback delivers to nobody (SHARD-619).
	cancel := start(func(conn net.Conn, err error) {
		mu.Lock()
		defer mu.Unlock()
		if abandoned {
			closeLate(port, conn)

			return
		}
		done <- result{conn, err}
	})
	defer cancel()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case r := <-done:
		if r.err != nil {
			return nil, fmt.Errorf("connect to guest vsock port %d: %w", port, r.err)
		}

		return r.conn, nil
	case <-timer.C:
		mu.Lock()
		abandoned = true
		mu.Unlock()
		// A buffered answer was written before abandoned was set, so it arrived before the deadline; honor it rather than close a healthy connection (SHARD-619).
		select {
		case r := <-done:
			if r.err != nil {
				return nil, fmt.Errorf("connect to guest vsock port %d: %w", port, r.err)
			}

			return r.conn, nil
		default:
		}

		return nil, fmt.Errorf("connect to guest vsock port %d: nothing listens within %s", port, timeout)
	}
}

// closeLate closes a connection that answered after the caller gave up, so a valid late answer leaks neither the conn nor a goroutine.
func closeLate(port uint32, conn net.Conn) {
	if conn == nil {
		return
	}
	if err := conn.Close(); err != nil {
		log.Printf("vsock port %d: close a connection that answered after the timeout: %v", port, err)
	}
}

// Network is the host end of the frames socketpair; nil when the VM was built without a network.
func (m *VM) Network() (*os.File, error) {
	if m.netHost == nil {
		return nil, errors.New("the vm has no network device")
	}

	return m.netHost, nil
}

var states = map[vz.VirtualMachineState]State{
	vz.VirtualMachineStateStopped:   StateStopped,
	vz.VirtualMachineStateRunning:   StateRunning,
	vz.VirtualMachineStatePaused:    StatePaused,
	vz.VirtualMachineStateError:     StateError,
	vz.VirtualMachineStateStarting:  StateStarting,
	vz.VirtualMachineStatePausing:   StatePausing,
	vz.VirtualMachineStateResuming:  StateResuming,
	vz.VirtualMachineStateStopping:  StateStopping,
	vz.VirtualMachineStateSaving:    StateSaving,
	vz.VirtualMachineStateRestoring: StateRestoring,
}

func cpuRange() Range {
	return Range{Min: uint64(vz.VirtualMachineConfigurationMinimumAllowedCPUCount()), Max: uint64(vz.VirtualMachineConfigurationMaximumAllowedCPUCount())}
}

func memoryRange() Range {
	return Range{Min: vz.VirtualMachineConfigurationMinimumAllowedMemorySize(), Max: vz.VirtualMachineConfigurationMaximumAllowedMemorySize()}
}

func cpus(n uint) uint {
	if n == 0 {
		return HostCPUs()
	}

	return n
}

// A restore refuses an identifier other than the saved one, so the caller persists what is made here.
func (m *VM) platform(vmc *vz.VirtualMachineConfiguration, cfg *Config) error {
	var id *vz.GenericMachineIdentifier
	var err error
	if cfg.MachineID == "" {
		id, err = vz.NewGenericMachineIdentifier()
	}
	if cfg.MachineID != "" {
		var raw []byte
		raw, err = base64.StdEncoding.DecodeString(cfg.MachineID)
		if err != nil {
			return fmt.Errorf("decode the machine identifier: %w", err)
		}
		id, err = vz.NewGenericMachineIdentifierWithData(raw)
	}
	if err != nil {
		return fmt.Errorf("machine identifier: %w", err)
	}

	platform, err := vz.NewGenericPlatformConfiguration(vz.WithGenericMachineIdentifier(id))
	if err != nil {
		return fmt.Errorf("platform configuration: %w", err)
	}
	vmc.SetPlatformVirtualMachineConfiguration(platform)
	m.id = base64.StdEncoding.EncodeToString(id.DataRepresentation())

	return nil
}

// panicBanner is the first line the arm64 kernel prints on a panic; VZ reports no state change for the in-process reboot that follows (SHARD-641).
var panicBanner = []byte("Kernel panic - not syncing")

// Panicked closes once the console prints panicBanner, so the shim can force the VM off when VZ reports nothing.
func (m *VM) Panicked() <-chan struct{} { return m.panicked }

// The console is read into a log file of at most max bytes; a drain scans it for the panic banner, as the guest's stdin is the vsock exec stream, not the serial line.
func (m *VM) console(vmc *vz.VirtualMachineConfiguration, path string, max int64) error {
	in, err := os.Open(os.DevNull)
	if err != nil {
		return fmt.Errorf("open %s: %w", os.DevNull, err)
	}
	// The shim outlives the daemon, so its bound holds the guest's console while the daemon is down.
	out, err := logfile.OpenBounded(path, max)
	if err != nil {
		return fmt.Errorf("open the console log: %w", err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("console pipe: %w", err)
	}
	// VZ gets the pipe write end, not the log; the drain owns the log and closing w ends it.
	m.files = append(m.files, in, w)

	attachment, err := vz.NewFileHandleSerialPortAttachment(in, w)
	if err != nil {
		return fmt.Errorf("console attachment: %w", err)
	}
	port, err := vz.NewVirtioConsoleDeviceSerialPortConfiguration(attachment)
	if err != nil {
		return fmt.Errorf("console device: %w", err)
	}
	vmc.SetSerialPortsVirtualMachineConfiguration([]*vz.VirtioConsoleDeviceSerialPortConfiguration{port})

	m.panicked = make(chan struct{})
	m.teeDone = make(chan struct{})
	go m.tee(r, out)

	return nil
}

// tee copies the console into out and fires panicked on the banner; File.Fd made w blocking, so it must never stop draining before EOF or the guest console wedges.
func (m *VM) tee(r *os.File, out io.WriteCloser) {
	defer close(m.teeDone)
	defer r.Close()
	// out is the drain's to close now, so its close error reaches Close through teeErr like a write error would.
	defer func() {
		if cerr := out.Close(); cerr != nil {
			m.teeMu.Lock()
			if m.teeErr == nil {
				m.teeErr = fmt.Errorf("close the console log: %w", cerr)
			}
			m.teeMu.Unlock()
		}
	}()

	var tail []byte
	buf := make([]byte, 64<<10)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			if _, werr := out.Write(chunk); werr != nil {
				m.teeMu.Lock()
				if m.teeErr == nil {
					m.teeErr = fmt.Errorf("write the console log: %w", werr)
				}
				m.teeMu.Unlock()
			}
			// Carry the tail of the last chunk so a banner split across a read boundary still matches.
			window := append(append([]byte(nil), tail...), chunk...)
			if bytes.Contains(window, panicBanner) {
				m.panicOnce.Do(func() { close(m.panicked) })
			}
			tail = lastBytes(window, len(panicBanner)-1)
		}
		if err != nil {
			return
		}
	}
}

func lastBytes(b []byte, k int) []byte {
	if len(b) <= k {
		return append([]byte(nil), b...)
	}

	return append([]byte(nil), b[len(b)-k:]...)
}

// Apple asks for a receive buffer four times the send buffer; at the macOS default of 4 KiB a peer refuses the third full frame (SHARD-384).
const (
	framesSendBuffer = 1 << 20
	framesRecvBuffer = 4 << 20
)

// frames is the datagram pair the VM and the daemon trade Ethernet frames on, each end sized to hold a burst either way.
func frames() (guest, host *os.File, err error) {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_DGRAM, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("network socketpair: %w", err)
	}
	guest = os.NewFile(uintptr(fds[0]), "vmnet-guest")
	host = os.NewFile(uintptr(fds[1]), "vmnet-host")
	for _, fd := range fds {
		if err := syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_SNDBUF, framesSendBuffer); err != nil {
			return nil, nil, errors.Join(fmt.Errorf("set the frames send buffer to %d: %w", framesSendBuffer, err), guest.Close(), host.Close())
		}
		if err := syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_RCVBUF, framesRecvBuffer); err != nil {
			return nil, nil, errors.Join(fmt.Errorf("set the frames receive buffer to %d: %w", framesRecvBuffer, err), guest.Close(), host.Close())
		}
	}

	return guest, host, nil
}

// Automatic and Uncached both hand a virtio guest corrupt reads; Cached is the mode Lima and vfkit settled on (SHARD-795).
const diskCaching = vz.DiskImageCachingModeCached

// Full synchronization passes a guest flush through to the host; the plain constructor leaves the mode to the framework default (SHARD-396).
const diskSync = vz.DiskImageSynchronizationModeFull

func disk(vmc *vz.VirtualMachineConfiguration, path string) error {
	if path == "" {
		return nil
	}

	attachment, err := vz.NewDiskImageStorageDeviceAttachmentWithCacheAndSync(path, false, diskCaching, diskSync)
	if err != nil {
		return fmt.Errorf("disk attachment for %s: %w", path, err)
	}
	block, err := vz.NewVirtioBlockDeviceConfiguration(attachment)
	if err != nil {
		return fmt.Errorf("block device: %w", err)
	}
	vmc.SetStorageDevicesVirtualMachineConfiguration([]vz.StorageDeviceConfiguration{block})

	return nil
}

// One frame per datagram is what the file-handle device wants; the daemon takes the host end by the network verb.
func (m *VM) network(vmc *vz.VirtualMachineConfiguration) error {
	guest, host, err := frames()
	if err != nil {
		return err
	}
	m.netHost = host
	m.files = append(m.files, guest, m.netHost)

	attachment, err := vz.NewFileHandleNetworkDeviceAttachment(guest)
	if err != nil {
		return fmt.Errorf("network attachment: %w", err)
	}
	device, err := vz.NewVirtioNetworkDeviceConfiguration(attachment)
	if err != nil {
		return fmt.Errorf("network device: %w", err)
	}
	mac, err := vz.NewMACAddress(net.HardwareAddr{0x02, 0x73, 0x68, 0x61, 0x72, 0x64})
	if err != nil {
		return fmt.Errorf("mac address: %w", err)
	}
	device.SetMACAddress(mac)
	vmc.SetNetworkDevicesVirtualMachineConfiguration([]*vz.VirtioNetworkDeviceConfiguration{device})

	return nil
}
