package firecracker_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/presmihaylov/shard/pkg/firecracker"
	"github.com/presmihaylov/shard/pkg/logfile"
)

// The test binary plays the jailer and firecracker when the driver execs it with this set; a die one makes either refuse at once.
const (
	fakeEnv          = "FIRECRACKER_FAKE"
	fakeDieEnv       = "FIRECRACKER_FAKE_DIE"
	fakeJailerDieEnv = "FIRECRACKER_FAKE_JAILER_DIE"
	// fakeJailEnv is the chroot the fake jailer hands the fake vmm, which takes every path it is told as inside it.
	fakeJailEnv = "FIRECRACKER_FAKE_JAIL"
	// starterEnv runs the test binary as a daemon that starts a vmm in the root it names, says the vmm's pid and exits.
	starterEnv = "FIRECRACKER_TEST_STARTER"
)

// floodBytes is what the fake vmm writes to its console on SIGUSR1, as a guest flooding the serial port, and floodDone the line after it.
const (
	floodBytes = 1 << 20
	floodDone  = "the flood is done\n"
)

// echoPort is the one guest port the fake listens on; a connect to any other is refused the way firecracker does it.
const echoPort = 5000

func TestMain(m *testing.M) {
	if ran, code := logfile.DrainRole(); ran {
		os.Exit(code)
	}
	if root := os.Getenv(starterEnv); root != "" {
		if err := startAndLeave(root); err != nil {
			fmt.Fprintln(os.Stderr, "starter:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	if os.Getenv(fakeEnv) == "1" && slices.Contains(os.Args[1:], "--exec-file") {
		if err := fakeJailer(); err != nil {
			fmt.Fprintln(os.Stderr, "fake jailer:", err)
			os.Exit(1)
		}

		return
	}
	if os.Getenv(fakeEnv) == "1" {
		if err := fakeVMM(); err != nil {
			fmt.Fprintln(os.Stderr, "fake firecracker:", err)
			os.Exit(1)
		}

		return
	}
	os.Setenv(fakeEnv, "1")
	os.Exit(m.Run())
}

// seen is what the fake was told, written beside its socket after every call so a test can read the order and the payloads.
type seen struct {
	Calls    []string          `json:"calls"`
	Machine  json.RawMessage   `json:"machine"`
	Boot     json.RawMessage   `json:"boot"`
	Drives   []json.RawMessage `json:"drives"`
	Network  json.RawMessage   `json:"network"`
	Vsock    json.RawMessage   `json:"vsock"`
	Load     json.RawMessage   `json:"load"`
	Snapshot json.RawMessage   `json:"snapshot"`
	State    string            `json:"state"`
}

// vmstate is what the fake's snapshot file holds: the devices as they were put in, which a load brings back.
type vmstate struct {
	Machine json.RawMessage   `json:"machine"`
	Boot    json.RawMessage   `json:"boot"`
	Drives  []json.RawMessage `json:"drives"`
	Network json.RawMessage   `json:"network"`
	Vsock   json.RawMessage   `json:"vsock"`
}

// jailerArgs is what the fake jailer was run with, written beside the chroot so a test can read it.
type jailerArgs struct {
	ID            string   `json:"id"`
	UID           int      `json:"uid"`
	GID           int      `json:"gid"`
	CgroupVersion string   `json:"cgroupVersion"`
	ParentCgroup  string   `json:"parentCgroup"`
	NewPidNS      bool     `json:"newPidNS"`
	Netns         string   `json:"netns,omitempty"`
	Limits        []string `json:"limits"`
	VMM           []string `json:"vmm"`
}

type limits []string

func (l *limits) String() string { return strings.Join(*l, ",") }

func (l *limits) Set(v string) error {
	*l = append(*l, v)

	return nil
}

// fakeJailer is the jailer without root: it makes the chroot, runs the exec file in a session of its own, writes its pid there and exits.
func fakeJailer() error {
	flags := flag.NewFlagSet("fake-jailer", flag.ContinueOnError)
	var args jailerArgs
	var resourceLimits limits
	flags.StringVar(&args.ID, "id", "", "")
	execFile := flags.String("exec-file", "", "")
	flags.IntVar(&args.UID, "uid", -1, "")
	flags.IntVar(&args.GID, "gid", -1, "")
	base := flags.String("chroot-base-dir", "", "")
	flags.StringVar(&args.CgroupVersion, "cgroup-version", "", "")
	flags.StringVar(&args.ParentCgroup, "parent-cgroup", "", "")
	flags.BoolVar(&args.NewPidNS, "new-pid-ns", false, "")
	flags.StringVar(&args.Netns, "netns", "", "")
	flags.Var(&resourceLimits, "resource-limit", "")
	if err := flags.Parse(os.Args[1:]); err != nil {
		return err
	}
	args.Limits, args.VMM = resourceLimits, flags.Args()
	if os.Getenv(fakeJailerDieEnv) != "" {
		fmt.Fprintln(os.Stderr, os.Getenv(fakeJailerDieEnv))

		return errors.New("told to die")
	}

	jail := filepath.Join(*base, filepath.Base(*execFile), args.ID)
	chroot := filepath.Join(jail, "root")
	if err := os.MkdirAll(chroot, 0o700); err != nil {
		return err
	}
	encoded, err := json.Marshal(args)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(jail, "jailer.json"), encoded, 0o600); err != nil {
		return err
	}
	vmm := exec.Command(*execFile, append([]string{"--id", args.ID}, args.VMM...)...)
	vmm.Env = []string{fakeEnv + "=1", fakeJailEnv + "=" + chroot, fakeDieEnv + "=" + os.Getenv(fakeDieEnv)}
	vmm.Stdout = os.Stdout
	vmm.Stderr = os.Stderr
	vmm.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := vmm.Start(); err != nil {
		return err
	}
	pidFile, err := os.OpenFile(filepath.Join(chroot, filepath.Base(*execFile)+".pid"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprint(pidFile, vmm.Process.Pid); err != nil {
		return errors.Join(err, pidFile.Close())
	}

	return pidFile.Close()
}

// startAndLeave boots the fake in root as the daemon does, says its pid and exits, leaving the vmm and its console drain behind.
func startAndLeave(root string) error {
	// The jailer this starts inherits the environment, and must not start another.
	if err := os.Unsetenv(starterEnv); err != nil {
		return err
	}
	_, info, err := firecracker.Start(context.Background(), jail(root, "a"), config(root))
	if err != nil {
		return err
	}
	fmt.Println(info.PID)

	return nil
}

// inJail is where a path the fake vmm is told lives on the host, the way a chroot resolves it.
func inJail(path string) string {
	return filepath.Join(os.Getenv(fakeJailEnv), path)
}

// fakeVMM is firecracker without KVM: the API on --api-sock, the vsock proxy on the uds_path, and a console line on stdout.
func fakeVMM() error {
	flags := flag.NewFlagSet("fake-firecracker", flag.ContinueOnError)
	flags.String("id", "", "")
	apiSock := flags.String("api-sock", "", "")
	if err := flags.Parse(os.Args[1:]); err != nil {
		return err
	}
	socket := inJail(*apiSock)
	if os.Getenv(fakeDieEnv) != "" {
		fmt.Fprintln(os.Stderr, os.Getenv(fakeDieEnv))

		return errors.New("told to die")
	}
	fmt.Println("fake firecracker console")

	listener, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	f := &fake{socket: socket, seen: seen{State: "Not started"}}
	if err := f.persist(); err != nil {
		return err
	}
	server := &http.Server{Handler: f} //nolint:gosec // a fake behind a unix socket needs no timeouts
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT, syscall.SIGUSR1)
	for sig := range signals {
		if sig != syscall.SIGUSR1 {
			break
		}
		if _, err := os.Stdout.Write(append(bytes.Repeat([]byte("x"), floodBytes), floodDone...)); err != nil {
			return err
		}
	}

	return errors.Join(listener.Close(), server.Close(), <-served)
}

type fake struct {
	socket string
	mu     sync.Mutex
	seen   seen
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)

		return
	}
	f.seen.Calls = append(f.seen.Calls, r.Method+" "+r.URL.Path)
	if r.Method == http.MethodGet && r.URL.Path == "/" {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"fake","state":%q,"vmm_version":"0.0.0","app_name":"Firecracker"}`, f.seen.State)

		return
	}
	booted := f.seen.State != "Not started"
	postBoot := r.Method == http.MethodPatch || r.URL.Path == "/snapshot/create"
	if booted && !postBoot {
		fault(w, http.StatusBadRequest, "The requested operation is not supported after starting the microVM.")

		return
	}
	if !booted && postBoot {
		fault(w, http.StatusBadRequest, "The requested operation is not supported before starting the microVM.")

		return
	}
	refusal, err := f.apply(r.Method, r.URL.Path, body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)

		return
	}
	if refusal != "" {
		fault(w, http.StatusBadRequest, refusal)

		return
	}
	if err := f.persist(); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)

		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// apply takes one call the way firecracker would; a refusal is in its own words, an error is the fake's own.
func (f *fake) apply(method, path string, body []byte) (string, error) {
	switch {
	case method == http.MethodPut && path == "/machine-config":
		var m struct {
			VCPUs int64 `json:"vcpu_count"`
		}
		if err := json.Unmarshal(body, &m); err != nil {
			return "", err
		}
		if m.VCPUs < 1 || m.VCPUs > 32 {
			return "The vCPU number is invalid!", nil
		}
		f.seen.Machine = body
	case method == http.MethodPut && path == "/boot-source":
		f.seen.Boot = body
	case method == http.MethodPut && strings.HasPrefix(path, "/drives/"):
		f.seen.Drives = append(f.seen.Drives, body)
	case method == http.MethodPut && strings.HasPrefix(path, "/network-interfaces/"):
		f.seen.Network = body
	case method == http.MethodPut && path == "/vsock":
		f.seen.Vsock = body
	case method == http.MethodPut && path == "/actions":
		if f.seen.Boot == nil {
			return "Cannot start microvm without kernel configuration.", nil
		}
		if err := f.listenVsock(); err != nil {
			return "", err
		}
		f.seen.State = "Running"
	case method == http.MethodPatch && path == "/vm":
		return f.patchVM(body)
	case method == http.MethodPut && path == "/snapshot/create":
		return f.createSnapshot(body)
	case method == http.MethodPut && path == "/snapshot/load":
		return f.loadSnapshot(body)
	default:
		return "no route for " + method + " " + path, nil
	}

	return "", nil
}

func (f *fake) patchVM(body []byte) (string, error) {
	var v struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		return "", err
	}
	switch v.State {
	case "Paused":
		f.seen.State = "Paused"
	case "Resumed":
		f.seen.State = "Running"
	default:
		return "Invalid vm state: " + v.State, nil
	}

	return "", nil
}

// createSnapshot writes the devices to the state path and a stand-in for the memory; firecracker wants the vCPUs stopped first.
func (f *fake) createSnapshot(body []byte) (string, error) {
	if f.seen.State != "Paused" {
		return "Cannot snapshot a running microVM.", nil
	}
	var params struct {
		StatePath  string `json:"snapshot_path"`
		MemoryPath string `json:"mem_file_path"`
	}
	if err := json.Unmarshal(body, &params); err != nil {
		return "", err
	}
	state, err := json.Marshal(vmstate{Machine: f.seen.Machine, Boot: f.seen.Boot, Drives: f.seen.Drives, Network: f.seen.Network, Vsock: f.seen.Vsock})
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(inJail(params.StatePath), state, 0o600); err != nil {
		return "", err
	}
	if err := os.WriteFile(inJail(params.MemoryPath), []byte("fake guest memory"), 0o600); err != nil {
		return "", err
	}
	f.seen.Snapshot = body

	return "", nil
}

// loadSnapshot brings the devices back with the tap and the vsock path the caller names; the microVM is paused unless told to resume.
func (f *fake) loadSnapshot(body []byte) (string, error) {
	var params struct {
		StatePath string `json:"snapshot_path"`
		Memory    struct {
			Path string `json:"backend_path"`
		} `json:"mem_backend"`
		ResumeVM bool `json:"resume_vm"`
		Network  []struct {
			ID      string `json:"iface_id"`
			HostDev string `json:"host_dev_name"`
		} `json:"network_overrides"`
		Vsock *struct {
			Path string `json:"uds_path"`
		} `json:"vsock_override"`
	}
	if err := json.Unmarshal(body, &params); err != nil {
		return "", err
	}
	blob, err := os.ReadFile(inJail(params.StatePath))
	if err != nil {
		return "Load snapshot error: " + err.Error(), nil
	}
	if _, err := os.Stat(inJail(params.Memory.Path)); err != nil {
		return "Load snapshot error: " + err.Error(), nil
	}
	var state vmstate
	if err := json.Unmarshal(blob, &state); err != nil {
		return "", err
	}
	f.seen.Machine, f.seen.Boot, f.seen.Drives, f.seen.Network, f.seen.Vsock = state.Machine, state.Boot, state.Drives, state.Network, state.Vsock
	for _, o := range params.Network {
		f.seen.Network, err = replace(f.seen.Network, "host_dev_name", o.HostDev)
		if err != nil {
			return "", err
		}
	}
	if params.Vsock != nil {
		f.seen.Vsock, err = replace(f.seen.Vsock, "uds_path", params.Vsock.Path)
		if err != nil {
			return "", err
		}
	}
	if err := f.listenVsock(); err != nil {
		return "", err
	}
	f.seen.Load = body
	f.seen.State = "Paused"
	if params.ResumeVM {
		f.seen.State = "Running"
	}

	return "", nil
}

// replace sets one string field of a JSON object, and keeps the rest as it was.
func replace(object json.RawMessage, field, value string) (json.RawMessage, error) {
	var fields map[string]any
	if err := json.Unmarshal(object, &fields); err != nil {
		return nil, err
	}
	fields[field] = value

	return json.Marshal(fields)
}

// listenVsock is the proxy firecracker opens at the uds_path on start: CONNECT <port> in, OK back, then the stream is the guest's.
func (f *fake) listenVsock() error {
	if f.seen.Vsock == nil {
		return nil
	}
	var v struct {
		Path string `json:"uds_path"`
	}
	if err := json.Unmarshal(f.seen.Vsock, &v); err != nil {
		return err
	}
	listener, err := net.Listen("unix", inJail(v.Path))
	if err != nil {
		return err
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go proxy(conn)
		}
	}()

	return nil
}

// proxy answers one host connection: the echo port accepts and echoes, any other port ends the connection without a word.
func proxy(conn net.Conn) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	line, err := reader.ReadString('\n')
	if err != nil {
		return
	}
	port, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "CONNECT ")))
	if err != nil || port != echoPort {
		return
	}
	if _, err := fmt.Fprintf(conn, "OK %d\n", port); err != nil {
		return
	}
	_, _ = io.Copy(conn, reader)
}

func fault(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"fault_message": message})
}

func (f *fake) persist() error {
	encoded, err := json.Marshal(f.seen)
	if err != nil {
		return err
	}
	if err := os.WriteFile(f.socket+".seen.json", encoded, 0o600); err != nil {
		return err
	}

	return os.WriteFile(f.socket+".pid", []byte(strconv.Itoa(os.Getpid())), 0o600)
}
