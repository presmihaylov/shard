package cli

import (
	"context"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/presmihaylov/shard/services/daemon"
)

// daemon runs the resident process systemd starts: the background work, the API socket and the sandbox lifecycle.
func (a App) daemon(ctx context.Context, args []string) error {
	flags := newFlags("daemon")
	logPath := flags.String("log", "", "")
	provider := flags.String("provider", "", "")
	timeout := flags.Duration("timeout", DefaultTimeout, "")
	var insecure, private, allowed []string
	flags.Var((*hostList)(&insecure), "insecure-registry", "")
	flags.Var((*hostList)(&private), "private-registry", "")
	flags.Var((*hostList)(&allowed), "allowed-registry", "")
	var storage *int64
	flags.Var(optionalMiB{&storage}, "storage-size", "")
	var allowPrivate, nameservers []string
	flags.Var((*commaList)(&allowPrivate), "egress-allow-private", "")
	flags.Var((*commaList)(&nameservers), "nameserver", "")
	var limits daemon.ImageLimits
	flags.Var(capBytes{&limits.Manifest}, "image-max-manifest-size", "")
	flags.Var(capBytes{&limits.Config}, "image-max-config-size", "")
	flags.Var(capBytes{&limits.Download}, "image-max-download-size", "")
	flags.Var(capBytes{&limits.Unpacked}, "image-max-unpacked-size", "")
	flags.Var(capBytes{&limits.File}, "image-max-file-size", "")
	flags.Var(capCount{&limits.Files}, "image-max-file-count", "")
	var forwardConns, forwardConnsPerPort int64
	flags.Var(capCount{&forwardConns}, "max-forward-conns", "")
	flags.Var(capCount{&forwardConnsPerPort}, "max-forward-conns-per-port", "")
	forwardIdle := flags.Duration("forward-idle-timeout", 0, "")
	var execLimits daemon.ExecLimits
	flags.Var(capCount{&execLimits.Execs}, "max-execs", "")
	flags.Var(capCount{&execLimits.ExecsPerSandbox}, "max-execs-per-sandbox", "")
	flags.Var(capBytes{&execLimits.ExecOutput}, "exec-output-budget", "")
	flags.Var(capCount{&execLimits.Followers}, "max-log-followers", "")
	flags.Var(capCount{&execLimits.FollowersPerSandbox}, "max-log-followers-per-sandbox", "")
	var snapshotBudget int64
	flags.Var(capBytes{&snapshotBudget}, "snapshot-max-total-size", "")
	var autostartWorkers int64
	flags.Var(capCount{&autostartWorkers}, "autostart-workers", "")

	if err := parseVerb(flags, args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("daemon takes no arguments, or the subcommand status, got %s", gotArgs(flags.Args()))
	}
	if err := a.noRemote("daemon"); err != nil {
		return err
	}
	if *forwardIdle < 0 {
		return fmt.Errorf("--forward-idle-timeout must not be negative, got %s", *forwardIdle)
	}

	return daemon.Run(ctx, daemon.Config{
		Version:           a.Version,
		Root:              a.Root,
		Out:               a.Out,
		Insecure:          insecure,
		PrivateRegistries: private,
		AllowedRegistries: allowed,
		PullTimeout:       *timeout,
		InitPath:          a.InitPath,
		Provider:          *provider,
		LogPath:           *logPath,
		StorageMiB:        storage,
		AllowPrivate:      allowPrivate,
		Nameservers:       nameservers,
		ImageLimits:       limits,
		ForwardLimits:     daemon.ForwardLimits{MaxConns: int(forwardConns), MaxConnsPerPort: int(forwardConnsPerPort), IdleTimeout: *forwardIdle},
		ExecLimits:        execLimits,
		SnapshotBudget:    snapshotBudget,
		AutostartWorkers:  autostartWorkers,
	})
}

// commaList is a flag that takes a comma-separated list, and may repeat.
type commaList []string

func (c *commaList) String() string { return strings.Join(*c, ",") }

func (c *commaList) Set(value string) error {
	for item := range strings.SplitSeq(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			*c = append(*c, item)
		}
	}

	return nil
}

// daemonStatus prints what the daemon on the socket says about itself, one field per line.
func (a App) daemonStatus(ctx context.Context, args []string) error {
	rest, format, err := parseFormatArgs("daemon status", args, formatTable)
	if err != nil {
		return err
	}
	if len(rest) != 0 {
		return fmt.Errorf("daemon status takes no arguments, got %s", gotArgs(rest))
	}

	c, err := a.localClient("daemon status")
	if err != nil {
		return err
	}

	d, err := c.Daemon(ctx)
	if err != nil {
		return err
	}

	var backoff []string
	for _, t := range d.Tasks {
		if t.State == daemon.TaskBackoff {
			backoff = append(backoff, t.Name)
		}
	}

	if format == formatJSON {
		if err := writeJSON(a.Out, d); err != nil {
			return err
		}

		return backoffError(backoff)
	}

	w := tabwriter.NewWriter(a.Out, 0, 0, 3, ' ', 0)
	fmt.Fprintf(w, "version\t%s\n", d.Version)
	fmt.Fprintf(w, "pid\t%d\n", d.PID)
	fmt.Fprintf(w, "started_at\t%s\n", d.StartedAt.UTC().Format(time.RFC3339))
	fmt.Fprintf(w, "socket\t%s\n", d.Socket)
	fmt.Fprintf(w, "provider\t%s\n", d.Provider)
	fmt.Fprintf(w, "pause\t%s\n", strconv.FormatBool(d.Capabilities.Pause))
	fmt.Fprintf(w, "resume\t%s\n", strconv.FormatBool(d.Capabilities.Resume))
	fmt.Fprintf(w, "fork\t%s\n", strconv.FormatBool(d.Capabilities.Fork))
	fmt.Fprintf(w, "port\t%s\n", strconv.FormatBool(d.Capabilities.Port))
	fmt.Fprintf(w, "plain_port\t%d\n", d.Proxy.PlainPort)
	fmt.Fprintf(w, "tls_port\t%d\n", d.Proxy.TLSPort)

	if err := w.Flush(); err != nil {
		return fmt.Errorf("write the output: %w", err)
	}

	if len(d.Tasks) == 0 {
		return nil
	}

	tw := tabwriter.NewWriter(a.Out, 0, 0, 3, ' ', 0)
	fmt.Fprintln(tw, "\ntask\tstate\trestarts\tlast_error")
	for _, t := range d.Tasks {
		fmt.Fprintf(tw, "%s\t%s\t%d\t%s\n", t.Name, t.State, t.Restarts, t.LastError)
	}
	if err := tw.Flush(); err != nil {
		return fmt.Errorf("write the output: %w", err)
	}

	return backoffError(backoff)
}

// backoffError fails a status whose task restarts in a loop: that is an unhealthy daemon, and the exit code says so to a script.
func backoffError(backoff []string) error {
	if len(backoff) == 0 {
		return nil
	}

	return fmt.Errorf("tasks in backoff: %s", strings.Join(backoff, ", "))
}

// shutdownTargets are the units systemd starts for a host going down. A park outside one would stop sandboxes for nothing.
var shutdownTargets = []string{"reboot.target", "poweroff.target", "halt.target", "kexec.target"}

// queuedJobs lists the jobs systemd has queued; a test replaces it.
var queuedJobs = func(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, "systemctl", "list-jobs", "--no-legend", "--no-pager").Output()
	if err != nil {
		return "", fmt.Errorf("systemctl list-jobs: %w", err)
	}

	return string(out), nil
}

// hostGoingDown says jobs, systemctl list-jobs lines of id, unit, type and state, hold the start of a shutdown target.
func hostGoingDown(jobs string) bool {
	for line := range strings.Lines(jobs) {
		fields := strings.Fields(line)
		if len(fields) >= 3 && slices.Contains(shutdownTargets, fields[1]) && fields[2] == "start" {
			return true
		}
	}

	return false
}

// daemonPark is shard-shutdown.service's ExecStop. It parks the sandboxes only when the host is going down, so a stop
// of the unit alone, or a restart of shard, leaves them running.
func (a App) daemonPark(ctx context.Context, args []string) error {
	flags := newFlags("daemon park")
	if err := parseVerb(flags, args); err != nil {
		return err
	}
	if rest := flags.Args(); len(rest) != 0 {
		return fmt.Errorf("daemon park takes no arguments, got %s", gotArgs(rest))
	}

	jobs, err := queuedJobs(ctx)
	if err != nil {
		return err
	}
	if !hostGoingDown(jobs) {
		fmt.Fprintln(a.Out, "no reboot, poweroff, halt or kexec is queued, so the sandboxes keep running")

		return nil
	}

	c, err := a.localClient("daemon park")
	if err != nil {
		return err
	}
	parked, err := c.Park(ctx)
	if err != nil {
		return err
	}

	fmt.Fprintf(a.Out, "parked %d, stuck %d, skipped %d\n", parked.Parked, parked.Stuck, parked.Skipped)
	if parked.Stuck > 0 {
		return fmt.Errorf("%d sandboxes did not park in time; the daemon log names them, and their next start repairs what the reboot cuts", parked.Stuck)
	}

	return nil
}
