package cli

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/client"
	"github.com/presmihaylov/shard/services/sandbox"
)

// create asks the daemon for a sandbox that runs only shard-init, and prints the id; the pull and start happen there, so the wait has no bound.
func (a App) create(ctx context.Context, args []string) error {
	req, err := parseCreate(args, a.stdin())
	if err != nil {
		return err
	}

	c, err := a.client()
	if err != nil {
		return err
	}

	sb, err := a.createAndWait(ctx, c, req)
	if err != nil {
		return err
	}

	return a.printCreated(sb)
}

// printCreated keeps stdout the id alone for a script, and names the new sandbox on stderr for a person.
func (a App) printCreated(sb client.Sandbox) error {
	if sb.Name != "" && a.Err != nil {
		if _, err := fmt.Fprintln(a.Err, "created sandbox "+sb.Name); err != nil {
			return fmt.Errorf("write the output: %w", err)
		}
	}

	return a.print(sb.ID)
}

// createAndWait blocks while the daemon creates in the background, so an operator sees the pull, then a ready sandbox or the reason it failed.
func (a App) createAndWait(ctx context.Context, c *client.Client, req sandbox.CreateRequest) (client.Sandbox, error) {
	sb, err := c.CreateSandboxAndWait(ctx, req, a.pullProgress())
	if err != nil {
		return client.Sandbox{}, inFlags(err)
	}
	if sb.State == models.StateFailed {
		return client.Sandbox{}, fmt.Errorf("sandbox %s failed to start: %s", sandboxName(sb), sb.FailedReason)
	}

	return sb, nil
}

// sandboxName is the sandbox as its user knows it: the name they gave, else the id.
func sandboxName(sb client.Sandbox) string { return cmp.Or(sb.Name, sb.ID) }

// resourceFlags names each resources field of the API as the flag that sets it.
var resourceFlags = strings.NewReplacer("resources.memory_mib", "--memory", "resources.vcpus", "--vcpus", "resources.disk_mib", "--disk", "resources.swap_mib", "--swap")

// inFlags words a refusal of the request's resources in the flags the operator typed.
func inFlags(err error) error {
	var refused *client.APIError
	if !errors.As(err, &refused) || refused.Code != models.CodeInvalidRequest {
		return err
	}

	message := resourceFlags.Replace(refused.Message)
	if message == refused.Message {
		return err
	}
	worded := *refused
	worded.Message = message

	return &worded
}

// parseCreate splits the flags and the image, and refuses a typo before the daemon is asked; in is what --sandbox-secrets - reads.
func parseCreate(args []string, in io.Reader) (sandbox.CreateRequest, error) {
	var req sandbox.CreateRequest

	flags := newFlags("create")
	sandboxFlags(flags, &req)
	flags.Var(sandboxSecretsFile{specs: &req.SandboxSecrets, in: in}, "sandbox-secrets", "")
	flags.StringVar(&req.Snapshot, "snapshot", "", "")
	flags.Var((*portList)(&req.Ports), "port", "")
	var refused error
	runFlags(flags, &refused)

	if err := parseVerb(flags, args); err != nil {
		return sandbox.CreateRequest{}, err
	}
	if refused != nil {
		return sandbox.CreateRequest{}, refused
	}
	if err := checkSandbox(flags, req); err != nil {
		return sandbox.CreateRequest{}, err
	}

	rest := flags.Args()
	if len(rest) > 1 {
		return sandbox.CreateRequest{}, errors.New("create takes no command; start one in the sandbox with shard " + helps["run"].usage[0])
	}
	if req.Snapshot != "" && len(rest) == 1 {
		return sandbox.CreateRequest{}, fmt.Errorf("create takes an image or --snapshot, never both: snapshot %s already names its image", req.Snapshot)
	}
	if req.Snapshot != "" {
		return req, nil
	}
	if len(rest) == 0 {
		return sandbox.CreateRequest{}, errors.New("create takes one image reference or --snapshot SNAPSHOT, got none")
	}

	req.Image = rest[0]

	return req, nil
}

// sandboxFlags are create's flags for the sandbox itself, which every command in it inherits.
func sandboxFlags(flags *flag.FlagSet, req *sandbox.CreateRequest) {
	flags.StringVar(&req.Name, "name", "", "")
	flags.Var((*envList)(&req.Env), "env", "")
	flags.Var(&secretList{names: &req.Secrets, env: &req.SecretEnv}, "secret", "")
	flags.Var((*sshKeyList)(&req.SSHKeys), "ssh-key", "")
	flags.Var((*vpnList)(&req.VPNs), "vpn", "")
	flags.StringVar(&req.Policy, "policy", "", "")
	flags.StringVar(&req.WorkDir, "workdir", "", "")
	flags.StringVar(&req.User, "user", "", "")
	flags.Var(optionalMiB{&req.Resources.MemoryMiB}, "memory", "")
	flags.Var((*cpuCount)(&req.Resources.VCPUs), "vcpus", "")
	flags.Var(sizeMiB{&req.Resources.DiskMiB}, "disk", "")
	flags.Var(optionalMiB{&req.Resources.SwapMiB}, "swap", "")
	flags.Var(graceFlag{&req.StopGraceSeconds}, "stop-grace", "")
}

// checkSandbox refuses what sandboxFlags parsed and the daemon would refuse only after a pull.
func checkSandbox(flags *flag.FlagSet, req sandbox.CreateRequest) error {
	// The spelling is checked here, so a name no verb could take back never costs the operator a pull.
	if named(flags) {
		if err := sandbox.ValidName(req.Name); err != nil {
			return err
		}
	}

	// A bound this large overflows the byte count it is turned into, and an overflow reads as unbounded.
	if req.Resources.MemoryMiB != nil && *req.Resources.MemoryMiB > sandbox.MaxMemoryMiB {
		return fmt.Errorf("--memory is a bound in MiB and no host holds that much, got %d", *req.Resources.MemoryMiB)
	}
	if req.Resources.VCPUs < 0 {
		return fmt.Errorf("--vcpus is a bound and cannot be negative, got %d", req.Resources.VCPUs)
	}
	if req.Resources.DiskMiB > sandbox.MaxDiskMiB {
		return fmt.Errorf("--disk is a bound in MiB and no host holds that much, got %d", req.Resources.DiskMiB)
	}
	if req.Resources.SwapMiB != nil && *req.Resources.SwapMiB > sandbox.MaxDiskMiB {
		return fmt.Errorf("--swap is in MiB and no host holds that much, got %d", *req.Resources.SwapMiB)
	}

	if req.Policy != "" {
		if err := sandbox.ValidPolicyName(req.Policy); err != nil {
			return err
		}
	}

	// An --env of the same name would either hide the placeholder or be hidden by it, and either is a surprise.
	secretOf := make(map[string]string, len(req.Secrets))
	for _, name := range req.Secrets {
		secretOf[sandbox.SecretVariable(req.SecretEnv, name)] = name
	}
	for _, entry := range req.Env {
		key, _, _ := strings.Cut(entry, "=")
		if name, ok := secretOf[key]; ok {
			return fmt.Errorf("--secret %s and --env %s name the same variable: the sandbox gets the placeholder as $%s, so drop the --env", name, key, key)
		}
	}

	return nil
}

// maxSandboxSecretsBytes bounds what --sandbox-secrets reads, as maxSecretBytes bounds one value.
const maxSandboxSecretsBytes = 4 << 20

// sandboxSecretsFile is --sandbox-secrets FILE, a JSON array of the secrets the sandbox owns; - reads it from stdin.
type sandboxSecretsFile struct {
	specs *[]sandbox.SandboxSecretSpec
	in    io.Reader
}

func (f sandboxSecretsFile) String() string { return "" }

// Set reads the file whole; a refusal names the flag and never quotes the file, which holds values.
func (f sandboxSecretsFile) Set(path string) error {
	if *f.specs != nil {
		return errors.New("--sandbox-secrets is given twice; put every secret in the one file")
	}

	src := f.in
	if path != "-" {
		file, err := os.Open(path)
		if err != nil {
			return fmt.Errorf("--sandbox-secrets: open the file: %w", err)
		}
		defer file.Close()
		src = file
	}
	if src == nil {
		return errors.New("--sandbox-secrets - reads standard input, and there is none")
	}

	blob, err := io.ReadAll(io.LimitReader(src, maxSandboxSecretsBytes+1))
	if err != nil {
		return fmt.Errorf("--sandbox-secrets: read %s: %w", path, err)
	}
	if len(blob) > maxSandboxSecretsBytes {
		return fmt.Errorf("--sandbox-secrets %s is longer than %d bytes", path, maxSandboxSecretsBytes)
	}

	decoder := json.NewDecoder(bytes.NewReader(blob))
	decoder.DisallowUnknownFields()
	specs := []sandbox.SandboxSecretSpec{}
	if err := decoder.Decode(&specs); err != nil || specs == nil {
		return fmt.Errorf("--sandbox-secrets %s is not a JSON array of {name, value, destinations, placeholder, env or no_env}", path)
	}
	// A second value after the array would otherwise be dropped, and the create would run without those secrets.
	if err := decoder.Decode(&json.RawMessage{}); !errors.Is(err, io.EOF) {
		return fmt.Errorf("--sandbox-secrets %s holds more than one JSON array", path)
	}
	*f.specs = specs

	return nil
}

// restartFlagNames are the flags of the restart policy, which only run takes, because only a run starts a supervised process.
var restartFlagNames = []string{"restart", "restart-retries", "restart-backoff"}

// runFlags takes the restart flags on a verb that supervises nothing, and keeps the refusal that points to run.
func runFlags(flags *flag.FlagSet, refused *error) {
	for _, name := range restartFlagNames {
		flags.Var(runFlag{name: name, refusal: refused}, name, "")
	}
}

// runFlag is one restart flag given to create or exec.
type runFlag struct {
	name    string
	refusal *error
}

func (r runFlag) String() string { return "" }

func (r runFlag) refused() {}

func (r runFlag) Set(value string) error {
	if *r.refusal == nil {
		*r.refusal = fmt.Errorf("--%s is a run flag: shard run SANDBOX --%s %s -- COMMAND", r.name, r.name, value)
	}

	return nil
}

// restartFlags is the policy as the flags spell it, before the daemon's seconds.
type restartFlags struct {
	policy  string
	retries int
	backoff time.Duration
}

// request turns the flags into the run body's policy, or nil for the daemon's unless-stopped.
func (r restartFlags) request() (*models.RestartSpec, error) {
	if r.policy == "" {
		if r.retries != 0 || r.backoff != 0 {
			return nil, errors.New("--restart-retries and --restart-backoff tune a policy, set --restart")
		}

		return nil, nil
	}

	if r.retries < 0 {
		return nil, fmt.Errorf("--restart-retries is a count and cannot be negative, got %d", r.retries)
	}
	if models.RestartPolicy(r.policy) != models.RestartOnFailure && r.retries != 0 {
		return nil, fmt.Errorf("--restart-retries is only for on-failure, the one policy that gives up, got --restart %s", r.policy)
	}

	spec := &models.RestartSpec{Policy: models.RestartPolicy(r.policy), Retries: r.retries}
	var err error
	if spec.Backoff, err = wholeSeconds("--restart-backoff", r.backoff); err != nil {
		return nil, err
	}

	return spec, nil
}

// wholeSeconds refuses what the daemon's seconds cannot carry; zero stays zero and takes the default.
func wholeSeconds(name string, d time.Duration) (int, error) {
	if d < 0 || d%time.Second != 0 {
		return 0, fmt.Errorf("%s is in whole seconds, got %s", name, d)
	}

	return int(d / time.Second), nil
}

// named says --name was given, so an explicit empty one is refused rather than read as no name.
func named(flags *flag.FlagSet) bool {
	set := false
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "name" {
			set = true
		}
	})

	return set
}

// cpuCount refuses a fraction by name, since vz hands a VM whole cpus and a rounded bound is not the one asked for.
type cpuCount int

func (c *cpuCount) String() string { return strconv.Itoa(int(*c)) }

func (c *cpuCount) Set(value string) error {
	n, err := strconv.Atoi(value)
	if err != nil {
		return errors.New("want a whole number of vCPUs; a fraction is never rounded")
	}
	*c = cpuCount(n)

	return nil
}

// envList refuses anything that is not an assignment, because a merge drops such an entry and
// create would then report success with the variable absent.
type envList []string

func (e *envList) String() string { return strings.Join(*e, ",") }

func (e *envList) Set(value string) error {
	key, _, found := strings.Cut(value, "=")
	if !found {
		return errors.New("want KEY=VALUE")
	}
	if key == "" {
		return errors.New("want a name before the =")
	}

	*e = append(*e, value)

	return nil
}

// vpnList is --vpn, which refuses a name the store could not hold before anything is pulled.
type vpnList []string

func (l *vpnList) String() string { return strings.Join(*l, ",") }

func (l *vpnList) Set(value string) error {
	if err := sandbox.ValidVPNName(value); err != nil {
		return err
	}
	if slices.Contains(*l, value) {
		return errors.New("the same vpn was given twice")
	}
	*l = append(*l, value)

	return nil
}

// sshKeyList is --ssh-key, which refuses a name the store could not hold before anything is pulled.
type sshKeyList []string

func (l *sshKeyList) String() string { return strings.Join(*l, ",") }

func (l *sshKeyList) Set(value string) error {
	if err := sandbox.ValidSSHKeyName(value); err != nil {
		return err
	}
	if slices.Contains(*l, value) {
		return errors.New("the same ssh key was given twice")
	}
	*l = append(*l, value)

	return nil
}

// secretList is --secret NAME or VAR=NAME, and refuses a name the store could not hold before anything is pulled.
type secretList struct {
	names *[]string
	env   *map[string]string
}

func (s *secretList) String() string {
	if s.names == nil {
		return ""
	}

	return strings.Join(*s.names, ",")
}

func (s *secretList) Set(value string) error {
	variable, name, aliased := strings.Cut(value, "=")
	if !aliased {
		name = value
	}
	if err := sandbox.ValidSecretName(name); err != nil {
		return err
	}
	if slices.Contains(*s.names, name) {
		return errors.New("the same secret was given twice")
	}

	if aliased && variable != name {
		if err := sandbox.ValidVariable(variable); err != nil {
			return err
		}
		if *s.env == nil {
			*s.env = map[string]string{}
		}
		(*s.env)[name] = variable
	}
	*s.names = append(*s.names, name)

	return nil
}
