package cli

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/size"
	"github.com/presmihaylov/shard/services/client"
	"github.com/presmihaylov/shard/services/daemon"
	"github.com/presmihaylov/shard/services/sandbox"
	"github.com/presmihaylov/shard/services/serve"
)

// helpWidth is the widest line a help prints, so every one reads on an 80-column terminal.
const helpWidth = 80

// verbHelp is what one verb, subcommand or noun prints for --help; the top level prints its summary.
type verbHelp struct {
	// usage is each way to call it, after the word shard.
	usage   []string
	summary string
	// about is the sentence its own help opens with, when it says more than the summary does.
	about string
	// intro is the paragraph after about, ahead of the options.
	intro []string
	args  []row
	flags []flagHelp
	// env is the variables it reads, which only the top level lists.
	env   []row
	notes []note
	// examples print as written, one call per line, so each pastes whole however wide it is.
	examples []string
	// spaced puts a blank line between the examples.
	spaced bool
}

// row is one line of a two-column list: an argument, a flag or a verb, and what it is.
type row struct{ left, text string }

// note is a part of a help after its options: a paragraph, or a titled table and the lines under it.
type note struct {
	title string
	rows  []row
	// lines keep their breaks and the indent each starts with; a long one wraps under itself.
	lines []string
}

// para is a note with no title, one line per sentence the help prints.
func para(lines ...string) note { return note{lines: lines} }

// manyNote is what a verb that takes several sandboxes does when one of them fails.
var manyNote = para(
	"With more than one sandbox, each ID prints as soon as that sandbox succeeds.",
	"If a sandbox fails, the command goes on to the next one.",
	"The failures print at the end, and the exit code is 1.",
)

// flagHelp is one flag as the help spells it, as --memory <size> or -f, --follow.
type flagHelp struct {
	spell string
	text  string
	// def is the default printed after the text, which for a flag that parses a zero is the one the daemon applies.
	def string
}

// wants is what a placeholder stands for, which a refusal of a value that does not parse names.
var wants = map[string]string{
	"<size>":     "a whole size with a unit, such as 512MiB or 2GiB; only 0 goes without one",
	"<duration>": "a duration such as 10s",
	"<n>":        "a whole number",
	"<format>":   "json or table",
}

// The arguments more than one verb takes.
var (
	imageArg   = row{"IMAGE", "image to use; downloaded if needed"}
	sandboxArg = row{"SANDBOX", "sandbox ID or name"}
	// sandboxesArg is the argument of a verb that takes several sandboxes and acts on each in turn.
	sandboxesArg = row{"SANDBOX", "sandbox ID or name; repeatable"}
	sourceArg    = row{"SANDBOX", "source sandbox ID or name"}
	argsArg      = row{"ARGS", "arguments for the command"}
	processArg   = row{"NAME", "process name"}
	snapshotArg  = row{"SNAPSHOT", "snapshot ID or name"}
	secretArg    = row{"NAME", "secret name"}
	sshKeyArg    = row{"NAME", "ssh key name"}
	vpnArg       = row{"NAME", "vpn name"}
	sshServerArg = row{"USER@HOST[:PORT]", "user and server; port 22 by default"}
	policyArg    = row{"NAME", "policy name"}
)

// signingKeyDefault is the key serve and every tokens verb use without --signing-key-file.
const signingKeyDefault = "<root>/" + serve.AuthDir + "/" + serve.SigningKeyFileName

// verbGroups is the top level: every verb once, under its heading, in the order it prints.
var verbGroups = []struct {
	title string
	verbs []string
}{
	{"Sandboxes", []string{"create", "run", "exec", "shell", "ssh", "ssh-config", "ssh-proxy", "list", "ps", "logs", "kill", "inspect", "stop", "start", "resize", "rebuild", "remove", "prune", "pause", "resume", "fork", "cp", "port"}},
	{"Images, snapshots, secrets, ssh keys, vpns and network policies", []string{"pull", "image", "snapshot", "secret", "ssh-key", "vpn", "policy"}},
	{"Host and access", []string{"capabilities", "daemon", "info", "serve", "setup", "tokens", "version"}},
}

// sandboxFlagHelps are create's flags for the sandbox itself, as sandboxFlags parses them.
var sandboxFlagHelps = []flagHelp{
	{"--name <name>", "sandbox name to use instead of its ID", ""},
	{"--env KEY=VALUE", "set an environment variable; repeatable", ""},
	{"--secret <[VAR=]NAME>", "let the sandbox use a stored secret, as $NAME or as $VAR; repeatable", ""},
	{"--vpn <name>", "let the sandbox use a stored vpn, as far as its policy allows; repeatable", ""},
	{"--ssh-key <name>", "let the sandbox log in to servers with a stored ssh key; repeatable", ""},
	{"--policy <name>", "outbound network policy", ""},
	{"--workdir <dir>", "default directory for commands", ""},
	{"--user <user>", "default user for commands", ""},
	{"--memory <size>", "memory limit; 512MiB by default on Firecracker and vz, none on gVisor, runc and Sysbox", ""},
	{"--vcpus <n>", "CPU count; 0 uses all available host CPUs, up to 32 on Firecracker", ""},
	{"--disk <size>", "disk limit; 0 uses the default", ""},
	{"--swap <size>", "swap file inside the disk limit; 2GiB by default on Firecracker and vz, 0 for none", ""},
	{"--stop-grace <duration>", "time each process gets to exit on stop, remove --force and kill, up to " + short(models.MaxStopGrace), short(models.StopGrace)},
}

// The flags more than one verb takes.
var (
	formatTableHelp = flagHelp{"--format <format>", "output format: json or table", string(formatTable)}
	formatJSONHelp  = flagHelp{"--format <format>", "output format: json or table", string(formatJSON)}
	signingKeyHelp  = flagHelp{"--signing-key-file <path>", "token signing key", signingKeyDefault}
	// The read-only tokens verbs find the registry through the key and never create one.
	registryKeyHelp = flagHelp{"--signing-key-file <path>", "locate the token registry beside this key", signingKeyDefault}
)

// The notes more than one verb prints.
var (
	namesNote   = note{title: "Names", lines: []string{"Use lower-case letters, digits, hyphens and underscores."}}
	secretsNote = note{title: "Secrets", lines: []string{
		"Store a secret with 'shard secret set', then select it with --secret.",
		"Commands receive $NAME with a placeholder instead of the secret value.",
		"In HTTPS request headers sent to approved destinations, shard replaces the",
		"placeholder with the secret. The secret value stays outside the sandbox.",
	}}
	networkNote = note{title: "Network access", lines: []string{
		noPolicyLine,
		"Use 'shard policy attach' to assign a policy after creation.",
	}}
	limitsNote     = note{title: "Resource limits", lines: []string{"Use sizes such as 512MiB or 2GiB, and whole numbers for CPUs.", "gVisor, runc and Sysbox refuse any --swap but 0."}}
	signingKeyNote = para("The default signing key is created automatically on first use.", "A custom signing key file must already exist.")
	hostOnlyNote   = para("Runs only on the daemon host and refuses --remote, " + client.RemoteEnv + " and a saved connection.")
	// noRemoteNote is hostOnlyNote for daemon and serve, which App.noRemote checks.
	noRemoteNote = para("Runs only on the daemon host. It refuses --remote and " + client.RemoteEnv + ", and ignores a saved connection.")
)

const noPolicyLine = "Without a policy, the sandbox can access the internet but not private networks."

// helps is the one help source, keyed by the words after shard; "" is the top level.
var helps = map[string]verbHelp{
	"": {
		usage: []string{"[OPTIONS] COMMAND [ARGS...]"},
		about: "A runtime for isolated sandboxes on your own infrastructure. (pre-alpha)",
		flags: []flagHelp{
			{"--root <dir>", "directory for local shard data", DefaultRoot},
			{"--remote <url>", "URL of the shard API server; HTTPS recommended", ""},
			{"--version", "show the client version", ""},
		},
		env: []row{
			{client.RemoteEnv, "API server URL; --remote overrides it"},
			{client.APIKeyEnv, "API key from shard tokens mint"},
			{client.CAFileEnv, "custom CA certificate file; HTTPS only"},
		},
		notes: []note{
			para(fmt.Sprintf("Set %s and %s for remote access.", client.RemoteEnv, client.APIKeyEnv), "Without a remote URL or a saved connection, shard connects to the local daemon."),
			{title: "Get started", lines: []string{"shard setup"}},
			{title: "For automated setup options", lines: []string{"shard setup --help"}},
		},
	},
	"create": {
		usage:   []string{"create [OPTIONS] IMAGE", "create [OPTIONS] --snapshot SNAPSHOT"},
		summary: "create a sandbox and print its ID",
		args:    []row{imageArg},
		flags: append(slices.Clone(sandboxFlagHelps),
			flagHelp{"--sandbox-secrets <file>", "secrets the sandbox owns, as a JSON array of {name, value, destinations, placeholder, env or no_env}; '-' reads input", ""},
			flagHelp{"--snapshot <id|name>", "create from a filesystem snapshot instead of an image", ""},
			flagHelp{"--port [HOST:]GUEST", "forward a port on the host's 127.0.0.1 to the sandbox; repeatable", ""},
		),
		notes: []note{
			para(
				"The sandbox starts with no processes.",
				"Use 'shard run' to start a supervised process in it, or 'shard exec' for a one-off command.",
				"The sandbox stays active until stopped.",
			),
			namesNote, secretsNote, networkNote, limitsNote,
		},
		examples: []string{
			"shard create --name web --memory 512MiB python:3.12",
			"shard create --name web-copy --snapshot web-files",
			"shard create --name worker --memory 512MiB --secret API_TOKEN python:3.12",
			"shard create --name web --port 8000 python:3.12",
		},
	},
	"run": {
		usage:   []string{"run SANDBOX [OPTIONS] [--] COMMAND [ARGS...]"},
		summary: "start a supervised process in a running sandbox",
		args:    []row{sandboxArg, {"COMMAND", "command to execute"}, argsArg},
		flags: []flagHelp{
			{"--name <name>", "process name; COMMAND's base name by default", ""},
			{"-e, --env KEY=VALUE", "set an environment variable; repeatable", ""},
			{"-w, --workdir <dir>", "directory for this process", ""},
			{"-u, --user <user>", "user for this process", ""},
			{"--restart <policy>", "restart policy", string(models.RestartUnlessStopped)},
			{"--restart-retries <n>", "restart limit for on-failure; default unlimited", ""},
			{"--restart-backoff <duration>", "initial restart delay, up to " + seconds(models.RestartBackoffCap), seconds(sandbox.DefaultRestartBackoff)},
			{"--attach", "stay for the output and exit with its code", ""},
		},
		notes: []note{
			para(
				"Prints the process name and returns; the process runs on in the background.",
				"A sandbox runs up to "+strconv.Itoa(models.MaxProcesses)+" processes, each under its own name.",
				"A run of an ended name replaces it, and its log keeps the earlier output.",
			),
			para(
				"With --attach, Ctrl+C detaches and leaves the process running.",
				"It exits with the process's last exit code, or 128 plus the ending signal.",
				"An exit code of "+strconv.Itoa(runFailedExitCode)+" means shard itself failed.",
			),
			{
				title: "Restarts",
				rows: []row{
					{string(models.RestartNo), "do not restart the process"},
					{string(models.RestartOnFailure), "restart after a nonzero exit"},
					{string(models.RestartAlways), "restart after any exit, and whenever the sandbox starts"},
					{string(models.RestartUnlessStopped), "like always, until 'shard kill' ends it (default)"},
				},
				lines: []string{
					"--restart-retries applies to on-failure only.",
					"Restart delays double after each restart, up to " + strconv.Itoa(models.RestartBackoffCap) + "s.",
					"When the daemon starts, it starts the sandboxes these policies bring back,",
					"except unless-stopped ones in a sandbox that 'shard stop' stopped.",
				},
			},
			{title: "Names", lines: []string{"Use up to " + strconv.Itoa(models.MaxProcessName) + " lower-case letters, digits, dots, hyphens and underscores."}},
		},
		examples: []string{
			"shard run web --name api -- python -m http.server",
			"shard run web --name db --restart on-failure --restart-retries 5 -- pg_ctlcluster 16 main start --foreground",
			"shard run web --restart no --attach -- python script.py",
		},
	},
	"exec": {
		usage:   []string{"exec [OPTIONS] SANDBOX COMMAND [ARGS...]"},
		summary: "execute a command in a running sandbox",
		args:    []row{sandboxArg, {"COMMAND", "command to execute"}, argsArg},
		flags: []flagHelp{
			{"-i, --interactive", "keep standard input open", ""},
			{"-t, --tty", "use a terminal; requires --interactive", ""},
			{"--env KEY=VALUE", "set an environment variable for this command; repeatable", ""},
			{"--workdir <dir>", "directory for this command", ""},
			{"--user <user>", "user for this command", ""},
		},
		notes: []note{para(
			"The command uses the sandbox's default directory and user unless overridden.",
			"The exit code is the command's exit code.",
			"To open a shell in the sandbox, use 'shard shell'.",
		)},
		examples: []string{"shard exec web python script.py", "shard exec --workdir /app web npm test", "shard exec -it web python"},
	},
	"shell": {
		usage:   []string{"shell [OPTIONS] SANDBOX"},
		summary: "open an interactive shell in a running sandbox",
		args:    []row{sandboxArg},
		flags: []flagHelp{
			{"--workdir <dir>", "directory for the shell", ""},
			{"--user <user>", "user for the shell", ""},
		},
		notes: []note{para(
			"The shell is bash if the sandbox has it, and sh if not. It keeps the PATH the image sets.",
			"It uses the sandbox's default directory and user unless overridden.",
			"Standard input must be a terminal. To run a command without one, use 'shard exec'.",
			"The exit code is the shell's exit code.",
		)},
		examples: []string{"shard shell web", "shard shell --workdir /app web", "shard shell --user root web"},
	},
	"ssh": {
		usage:   []string{"ssh [OPTIONS] SANDBOX [SSH-OPTION...] [-- COMMAND [ARGS...]]"},
		summary: "connect to a running sandbox with ssh",
		args: []row{
			sandboxArg,
			{"SSH-OPTION", "option for ssh, such as -L 9222:localhost:9222"},
			{"COMMAND", "command to run instead of a shell"},
			argsArg,
		},
		flags: []flagHelp{{"--user <user>", "user to log in as", "root"}},
		notes: []note{
			para(
				"Runs the ssh on your PATH with the options 'shard ssh-config' prints.",
				"Options for ssh go after the sandbox, and a command after --.",
				"-L and -D reach ports on the sandbox's 127.0.0.1 only.",
				"Agent forwarding, X11 and -R are refused.",
				"ssh asks for no password or key: access to the API is the check.",
				"The exit code is ssh's exit code.",
			),
		},
		examples: []string{"shard ssh web1", "shard ssh web1 -- pg_dump app", "shard ssh web1 -L 9222:localhost:9222", "shard ssh --user app web1"},
	},
	"ssh-config": {
		usage:   []string{"ssh-config"},
		summary: "print the ssh config that reaches sandboxes as SANDBOX.shard",
		notes: []note{para(
			"Every host that ends in .shard connects to that sandbox, as root by default.",
			"Use it with -F in ssh, scp or rsync, or add it to ~/.ssh/config.",
			"It reaches the daemon this command reaches, with a known_hosts file of its own.",
		)},
		examples: []string{"scp -F <(shard ssh-config) a.txt web1.shard:/tmp/", "shard ssh-config >> ~/.ssh/config"},
	},
	"ssh-proxy": {
		usage:   []string{"ssh-proxy SANDBOX.shard"},
		summary: "carry one ssh connection into a sandbox, as ssh's ProxyCommand",
		args:    []row{{"SANDBOX.shard", "sandbox ID or name, with the .shard that ssh's %n keeps"}},
		notes: []note{para(
			"ssh runs it, from the config 'shard ssh-config' prints.",
			"It pins the daemon's host key, then relays until either side ends.",
		)},
	},
	"list": {
		usage:   []string{"list [OPTIONS]"},
		summary: "list active sandboxes",
		flags: []flagHelp{
			{"--all", "include stopped sandboxes", ""},
			{"-q, --quiet", "print only sandbox IDs, one per line", ""},
			formatTableHelp,
		},
		notes: []note{
			para("Table columns: ID, NAME, IMAGE, STATE, UPTIME, PROCESSES and POLICY.", "PROCESSES counts the running processes of all the sandbox has."),
			para("Use --quiet to pass the IDs to another command, as in 'shard stop $(shard list -q)'.", "--quiet cannot be combined with --format."),
		},
		examples: []string{"shard list", "shard list --all", "shard list --format json", "shard list -q"},
	},
	"ps": {
		usage:    []string{"ps [OPTIONS] SANDBOX"},
		summary:  "list the processes of a sandbox",
		args:     []row{sandboxArg},
		flags:    []flagHelp{formatTableHelp},
		notes:    []note{para("Table columns: NAME, STATE, RESTARTS, EXIT, POLICY and COMMAND.", "A state is running, restarting, exited, killed, gave-up or stopped.")},
		examples: []string{"shard ps web", "shard ps --format json web"},
	},
	"logs": {
		usage:   []string{"logs SANDBOX [NAME] [OPTIONS]"},
		summary: "show output from a process",
		args:    []row{sandboxArg, processArg},
		flags:   []flagHelp{{"-f, --follow", "show new output until the process ends or the sandbox stops", ""}},
		notes: []note{para(
			"Without a NAME, shows the sandbox's only process; with several, name one.",
			"The output of every run of the process is kept, restarts included.",
		)},
		examples: []string{"shard logs web", "shard logs web api -f"},
	},
	"kill": {
		usage:   []string{"kill SANDBOX NAME [OPTIONS]"},
		summary: "stop a process and cancel its restarts",
		args:    []row{sandboxArg, processArg},
		flags:   []flagHelp{{"--force", "kill at once instead of asking the process to exit", ""}},
		notes: []note{para(
			"The process gets the sandbox's --stop-grace from create, else "+short(models.StopGrace)+", to exit before it is terminated.",
			"The sandbox stays running, and only an always policy brings the process back.",
			"Use 'shard run' with the same name to start it again.",
		)},
		examples: []string{"shard kill web api", "shard kill web api --force"},
	},
	"inspect": {
		usage:    []string{"inspect [OPTIONS] SANDBOX"},
		summary:  "show detailed information about a sandbox",
		args:     []row{sandboxArg},
		flags:    []flagHelp{formatJSONHelp},
		examples: []string{"shard inspect web", "shard inspect --format table web"},
	},
	"stop": {
		usage:   []string{"stop [OPTIONS] SANDBOX [SANDBOX...]"},
		summary: "stop sandboxes and preserve their files",
		args:    []row{sandboxesArg},
		flags:   []flagHelp{{"--grace <duration>", "time each process gets to exit, up to " + short(models.MaxStopGrace) + "; 0s kills at once", ""}},
		notes: []note{
			para(
				"Each process gets a grace to exit before it is terminated: --grace,",
				"else the sandbox's --stop-grace from create, else "+short(models.StopGrace)+".",
				"A paused sandbox runs nothing, so it ends at once, with its files as they were at the pause.",
				"Files remain available, but memory and process state are lost.",
			),
			para("Use 'shard start' to start the sandbox again.", "Use 'shard snapshot create' to save its files as a snapshot."),
			manyNote,
		},
		examples: []string{"shard stop web", "shard stop --grace 2m web", "shard stop web worker", "shard stop $(shard list -q)"},
	},
	"start": {
		usage:    []string{"start SANDBOX"},
		summary:  "start a stopped sandbox with its saved files",
		args:     []row{sandboxArg},
		notes:    []note{para("Processes with the always or unless-stopped policy start again, except those killed.")},
		examples: []string{"shard start web"},
	},
	"remove": {
		usage:   []string{"remove [OPTIONS] SANDBOX [SANDBOX...]"},
		summary: "remove sandboxes and their files",
		args:    []row{sandboxesArg},
		flags:   []flagHelp{{"--force", "stop each sandbox first if needed; ignore a missing sandbox", ""}},
		notes: []note{
			para(
				"Stop a running or paused sandbox before removal, or use --force.",
				"A sandbox with an image download in progress can be removed directly.",
			),
			manyNote,
		},
		examples: []string{"shard remove web", "shard remove --force web", "shard remove --force web worker"},
	},
	"pause": {
		usage:   []string{"pause SANDBOX [SANDBOX...]"},
		summary: "suspend sandboxes and save their state",
		args:    []row{sandboxesArg},
		notes: []note{
			para(
				"Memory and files are saved so its processes can continue after resume.",
				"The sandbox must be running. Availability depends on the provider.",
			),
			manyNote,
		},
		examples: []string{"shard pause web", "shard pause web worker"},
	},
	"resume": {
		usage:    []string{"resume SANDBOX [SANDBOX...]"},
		summary:  "resume paused sandboxes from their saved state",
		args:     []row{sandboxesArg},
		notes:    []note{para("Processes continue from where they paused."), manyNote},
		examples: []string{"shard resume web", "shard resume web worker"},
	},
	"prune": {
		usage:   []string{"prune [OPTIONS]"},
		summary: "remove all stopped sandboxes",
		about:   "Remove every stopped sandbox and its files, and print the ID of each one removed.",
		flags:   []flagHelp{{"--force", "remove without asking for confirmation", ""}},
		notes: []note{para(
			"Running and paused sandboxes are never removed.",
			"Before it removes anything, prune lists the stopped sandboxes and asks for confirmation.",
			"Without a terminal, it refuses unless --force is given.",
		)},
		examples: []string{"shard prune", "shard prune --force"},
	},
	"resize": {
		usage:   []string{"resize [OPTIONS] SANDBOX"},
		summary: "change a stopped sandbox's memory, CPUs, disk or swap",
		args:    []row{sandboxArg},
		flags: []flagHelp{
			{"--memory <size>", "memory limit; 0 is 512MiB on Firecracker and vz, none on gVisor, runc and Sysbox", ""},
			{"--vcpus <n>", "CPU count; 0 uses all available host CPUs, up to 32 on Firecracker", ""},
			{"--disk <size>", "disk limit; it only grows, and only where 'shard capabilities' says disk_grow", ""},
			{"--swap <size>", "swap file inside the disk limit; 0 for none, Firecracker and vz only", ""},
		},
		notes: []note{para(
			"The sandbox must be stopped. A bound left out keeps its value.",
			"The disk and its filesystem grow at once; memory, CPUs and swap apply from the next 'shard start'.",
			"Prints the sandbox ID.",
		)},
		examples: []string{"shard resize --memory 4GiB --vcpus 4 web", "shard resize --disk 30GiB web"},
	},
	"rebuild": {
		usage:   []string{"rebuild --image IMAGE [--keep PATH...] SANDBOX"},
		summary: "move a sandbox to another image and keep chosen folders",
		args:    []row{sandboxArg},
		flags: []flagHelp{
			{"--image <image>", "image to move to; name a digest or a new tag, as a tag already on the host is not looked up again", ""},
			{"--keep <path>", "absolute path whose changes move to the new image; repeat for more", ""},
		},
		notes: []note{
			para(
				"Takes a running or a stopped sandbox, and leaves it running on the new image.",
				"It keeps its ID, name, settings, secrets, policy, ports and processes.",
				"Processes with a restart policy other than 'no' start again.",
				"Prints the sandbox ID.",
			),
			para(
				"Every change outside the kept paths is deleted: installed packages, /tmp and all other files.",
				"A kept path holds the sandbox's own changes over what the new image has there.",
			),
			para(
				"If the sandbox does not start on the new image, it goes back to the old image with all its files, and the command fails.",
				"A sandbox that ran before then runs again; one that was stopped stays stopped.",
				"Availability depends on the provider.",
			),
		},
		examples: []string{"shard rebuild --image debian:13 --keep /home web", "shard rebuild --image debian:13 --keep /home --keep /srv/data web"},
	},
	"fork": {
		usage:   []string{"fork [OPTIONS] SANDBOX"},
		summary: "create a sandbox from a running sandbox's memory and files",
		args:    []row{sourceArg},
		flags:   []flagHelp{{"--name <name>", "name for the new sandbox", ""}},
		notes: []note{para(
			"The source briefly pauses, then continues running.",
			"The new sandbox starts from the captured state and has independent files.",
			"Prints the new sandbox ID. Availability depends on the provider.",
		)},
		examples: []string{"shard fork --name web-copy web"},
	},
	"cp": {
		usage:   []string{"cp [OPTIONS] SOURCE SANDBOX:PATH", "cp SANDBOX:PATH DESTINATION"},
		summary: "copy files or directories between your machine and a running sandbox",
		args: []row{
			{"SOURCE, DESTINATION", "path on your machine"},
			{"SANDBOX:PATH", "sandbox ID or name, followed by a path"},
		},
		flags: []flagHelp{{"--user <user>", "user for copies into the sandbox; defaults to its user", ""}},
		notes: []note{para(
			"When the destination is a directory, the source is copied inside it.",
			"Prefix local paths that contain a colon with './' or '/'.",
			"Successful copies produce no output.",
		)},
		examples: []string{"shard cp ./app web:/srv/", "shard cp web:/tmp/results.json ./results.json"},
	},
	"port": {
		usage:   []string{"port COMMAND [OPTIONS] [ARGS...]"},
		summary: "forward host ports to ports inside sandboxes",
		notes: []note{para(
			"A forward carries TCP from a host port to a port on the sandbox's 127.0.0.1.",
			"It belongs to the sandbox, and listens whenever the sandbox runs.",
		)},
	},
	"port add": {
		usage:   []string{"port add [OPTIONS] SANDBOX [HOST:]GUEST"},
		summary: "forward a host port to a port inside a sandbox",
		about:   "Forward a host port to a port inside a sandbox, or change the forward it has.",
		args: []row{
			sandboxArg,
			{"HOST", "port on the host; the guest port when omitted"},
			{"GUEST", "port the program in the sandbox listens on, on 127.0.0.1"},
		},
		flags: []flagHelp{{"--public", "listen on 0.0.0.0, every interface of the host, not 127.0.0.1", ""}},
		notes: []note{
			para(
				"Prints each address of the host the port is reachable on.",
				"A running sandbox takes the forward at once; any other from its next start.",
				"The forward survives a stop, a start and a host reboot. A fork does not copy it.",
			),
			para(
				"Add the same host port again to change its guest port or its visibility.",
				"--public is the only way to listen beyond this host; it opens the port to",
				"every network the host is on.",
			),
		},
		examples: []string{"shard port add web 8000", "shard port add web 9000:8000", "shard port add web 9000:8000 --public"},
	},
	"port list": {
		usage:   []string{"port list [OPTIONS] [SANDBOX]"},
		summary: "list forwarded host ports",
		about:   "List the host ports forwarded into one sandbox, or into every sandbox.",
		args:    []row{{"SANDBOX", "sandbox ID or name; every sandbox when omitted"}},
		flags:   []flagHelp{formatTableHelp},
		notes: []note{para(
			"Table columns: SANDBOX, HOST, GUEST, VISIBILITY and REACHABLE-ON.",
			"REACHABLE-ON shows a dash while the sandbox is not running.",
		)},
		examples: []string{"shard port list", "shard port list web", "shard port list --format json"},
	},
	"port remove": {
		usage:    []string{"port remove SANDBOX HOST"},
		summary:  "stop forwarding a host port",
		args:     []row{sandboxArg, {"HOST", "host port the forward listens on"}},
		notes:    []note{para("Closes the listener and the connections it carries.")},
		examples: []string{"shard port remove web 9000"},
	},
	"pull": {
		usage:    []string{"pull IMAGE"},
		summary:  "download an image",
		args:     []row{{"IMAGE", "image reference, such as python:3.12"}},
		notes:    []note{para("Prints the image reference and digest when the download finishes."), hostOnlyNote},
		examples: []string{"shard pull python:3.12"},
	},
	"image": {
		usage:   []string{"image COMMAND [OPTIONS] [ARGS...]"},
		summary: "manage downloaded images",
	},
	"image list": {
		usage:    []string{"image list [OPTIONS]"},
		summary:  "list downloaded images",
		flags:    []flagHelp{formatTableHelp},
		notes:    []note{hostOnlyNote},
		examples: []string{"shard image list", "shard image list --format json"},
	},
	"image load": {
		usage:   []string{"image load [OPTIONS]"},
		summary: "load an image from a docker save archive",
		about:   "Load the images of a docker save archive, so a sandbox can be created from them without a registry.",
		flags: []flagHelp{
			{"-i, --input <file>", "archive to read; standard input when absent", ""},
			{"--tag <image>", "name for the archive's one image, or which of several to load", ""},
		},
		notes: []note{
			para(
				"Without --tag, every image is loaded under the tags it was saved with.",
				"An image built for another platform is refused.",
				"Prints the reference and digest of each loaded image.",
			),
			hostOnlyNote,
		},
		examples: []string{"docker save app:v1 -o app.tar && shard image load -i app.tar", "shard image load --tag app:v1 < app.tar"},
	},
	"image remove": {
		usage:    []string{"image remove [OPTIONS] IMAGE"},
		summary:  "delete a downloaded image",
		args:     []row{{"IMAGE", "image reference"}},
		flags:    []flagHelp{{"--force", "delete the image even if a sandbox or snapshot uses it", ""}},
		notes:    []note{hostOnlyNote},
		examples: []string{"shard image remove python:3.12"},
	},
	"image prune": {
		usage:    []string{"image prune"},
		summary:  "delete unused images",
		about:    "Delete images that no sandbox or snapshot uses.",
		notes:    []note{para("Images used by stopped sandboxes are also kept."), hostOnlyNote},
		examples: []string{"shard image prune"},
	},
	"snapshot": {
		usage:   []string{"snapshot COMMAND [OPTIONS] [ARGS...]"},
		summary: "save and manage filesystem snapshots",
	},
	"snapshot create": {
		usage:   []string{"snapshot create [OPTIONS] SANDBOX"},
		summary: "save a stopped sandbox's files as a snapshot",
		about:   "Save a stopped sandbox's files as a snapshot and print its ID.",
		args:    []row{sourceArg},
		flags:   []flagHelp{{"--name <name>", "snapshot name to use instead of its ID", ""}},
		notes: []note{para(
			"Stop the sandbox first.",
			"Snapshots contain files, not memory or process state.",
			"They remain available after the source sandbox is removed.",
		)},
		examples: []string{"shard stop web", "shard snapshot create --name web-base web"},
	},
	"snapshot list": {
		usage:    []string{"snapshot list [OPTIONS]"},
		summary:  "list snapshots",
		about:    "List filesystem snapshots.",
		flags:    []flagHelp{formatTableHelp},
		notes:    []note{para("Table columns: ID, NAME, SOURCE, IMAGE, SIZE and CREATED.")},
		examples: []string{"shard snapshot list", "shard snapshot list --format json"},
	},
	"snapshot inspect": {
		usage:    []string{"snapshot inspect [OPTIONS] SNAPSHOT"},
		summary:  "show detailed information about a snapshot",
		args:     []row{snapshotArg},
		flags:    []flagHelp{formatJSONHelp},
		examples: []string{"shard snapshot inspect web-base", "shard snapshot inspect --format table web-base"},
	},
	"snapshot remove": {
		usage:    []string{"snapshot remove SNAPSHOT"},
		summary:  "delete a snapshot and its files",
		args:     []row{snapshotArg},
		notes:    []note{para("Sandboxes created from the snapshot keep their own files.")},
		examples: []string{"shard snapshot remove web-base"},
	},
	"secret": {
		usage:   []string{"secret COMMAND [OPTIONS] [ARGS...]"},
		summary: "manage secrets and sandbox access to them",
		notes: []note{para(
			"Secret values stay outside the sandbox.",
			"They are inserted into HTTPS request headers sent to approved destinations.",
		)},
	},
	"secret set": {
		usage:   []string{"secret set [OPTIONS] NAME [VALUE]"},
		summary: "store or update a secret",
		args: []row{
			{"NAME", "secret name; upper-case letters, digits and underscores"},
			{"VALUE", "secret value; omit it to read from input or a hidden prompt"},
		},
		flags: []flagHelp{
			{"--dest, --destination <host>", "approved destination; required and repeatable; '*' alone is every host", ""},
			{"--placeholder <string>", "value visible inside the sandbox", "mock-NAME"},
			{"--sandbox <id|name>", "store the secret on this sandbox alone; it is removed with the sandbox", ""},
			{"--env <VAR>", "with --sandbox, put the placeholder in $VAR instead of $NAME", ""},
			{"--no-env", "with --sandbox, put the placeholder in no variable", ""},
		},
		notes: []note{
			para(
				"The sandbox receives the placeholder instead of the secret value.",
				"In HTTPS request headers sent to approved destinations, shard puts the value in its place.",
			),
			para(
				"A destination of '*', on its own, sends the value to every host. Quote it, or the shell expands it into file names.",
				"Network policies still decide which hosts the sandbox can reach.",
			),
			para(
				"Set an existing secret again to update its value.",
				"Custom placeholders can contain letters, digits, underscores, hyphens and dots.",
			),
			para(
				"With --sandbox, the secret belongs to that sandbox: another sandbox can use the same name and placeholder.",
				"A new value or destinations take effect at once, even while the sandbox runs.",
				"A new secret with --no-env also goes into a running sandbox; any other change needs it created or stopped.",
			),
			para("Avoid secret values in command arguments. Use input or the hidden prompt."),
		},
		examples: []string{
			"shard secret set --destination api.example.com API_TOKEN",
			`printf '%s' "$TOKEN" | shard secret set --sandbox web --destination api.example.com --env API_KEY AGENT_KEY`,
			`printf '%s' "$TOKEN" | shard secret set --destination api.example.com API_TOKEN`,
			`printf '%s' "$TOKEN" | shard secret set --destination '*' API_TOKEN`,
		},
	},
	"secret list": {
		usage:    []string{"secret list [OPTIONS]"},
		summary:  "list secrets without their values",
		flags:    []flagHelp{{"--sandbox <id|name>", "list the secrets of this sandbox: its own and the ones granted to it", ""}, formatTableHelp},
		notes:    []note{para("Shows secret names, approved destinations, placeholders and update times.")},
		examples: []string{"shard secret list", "shard secret list --format json", "shard secret list --sandbox web"},
	},
	"secret remove": {
		usage:    []string{"secret remove [OPTIONS] NAME"},
		summary:  "delete a secret",
		about:    "Delete a stored secret.",
		args:     []row{secretArg},
		flags:    []flagHelp{{"--force", "delete the secret even if a sandbox uses it", ""}, {"--sandbox <id|name>", "take the secret off this sandbox: its own secret, or a grant", ""}},
		examples: []string{"shard secret remove API_TOKEN", "shard secret remove --sandbox web AGENT_KEY"},
	},
	"secret grant": {
		usage:   []string{"secret grant [OPTIONS] SANDBOX NAME"},
		summary: "let a sandbox use a secret",
		about:   "Let a sandbox use a stored secret.",
		args:    []row{sandboxArg, secretArg},
		flags: []flagHelp{
			{"--env <VAR>", "put the placeholder in $VAR instead of $NAME", ""},
			{"--no-env", "set no variable; the sandbox may be running or paused", ""},
		},
		notes: []note{
			para(
				"The sandbox must be created or stopped.",
				"Its commands receive the secret's placeholder as $NAME, or as $VAR with --env.",
			),
			para(
				"With --no-env the sandbox may also be running or paused, if a policy or a secret already sends its traffic through the proxy.",
				"Pass the placeholder, which shard secret list prints, to each command that needs it, such as through exec --env.",
			),
			para("One sandbox cannot hold two secrets with the same placeholder. Different sandboxes can."),
		},
		examples: []string{
			"shard secret grant web API_TOKEN",
			"shard secret grant --env GITHUB_TOKEN web TENANT_A_GITHUB_TOKEN",
			"shard secret grant --no-env web API_TOKEN",
		},
	},
	"secret ungrant": {
		usage:   []string{"secret ungrant SANDBOX NAME"},
		summary: "remove a sandbox's access to a secret",
		args:    []row{sandboxArg, secretArg},
		notes: []note{para(
			"The sandbox must be created or stopped.",
			"A grant made with --no-env can also be removed from a running or paused sandbox.",
		)},
		examples: []string{"shard secret ungrant web API_TOKEN"},
	},
	"ssh-key": {
		usage:   []string{"ssh-key COMMAND [OPTIONS] [ARGS...]"},
		summary: "manage ssh keys and sandbox access to them",
		notes: []note{
			para(
				"A sandbox logs in to servers with a key it can never read.",
				"The private key stays on the host, where shard signs each login to an allowed server.",
			),
			para(
				"In the sandbox, use ssh, scp, rsync and git as usual, with no key file.",
				"ssh -L and -W work. shard refuses ssh -R, -A and -X.",
			),
		},
		examples: []string{
			"shard ssh-key create web",
			"shard ssh-key allow web deploy@web-1.example.com",
			"shard ssh-key grant agent web",
		},
	},
	"ssh-key create": {
		usage:   []string{"ssh-key create NAME"},
		summary: "make an ssh key and print its public half",
		args:    []row{sshKeyArg},
		notes: []note{para(
			"Add the printed line to ~/.ssh/authorized_keys on each server, then allow the server with 'shard ssh-key allow'.",
			"The private half stays on the host and is never printed.",
		)},
		examples: []string{"shard ssh-key create web"},
	},
	"ssh-key set": {
		usage:   []string{"ssh-key set [OPTIONS] NAME"},
		summary: "store or replace an ssh key you have",
		args:    []row{sshKeyArg},
		flags:   []flagHelp{{"--force", "replace the key even if a server does not accept the new one", ""}},
		notes: []note{
			para("Reads the private key from input. A key with a passphrase is refused."),
			para(
				"To replace a key, shard first logs in with the new one to every server the key is allowed on.",
				"If one of them refuses, nothing changes. Open connections stay open.",
			),
		},
		examples: []string{"shard ssh-key set aws < aws.pem"},
	},
	"ssh-key allow": {
		usage:   []string{"ssh-key allow NAME USER@HOST[:PORT] [OPTIONS]"},
		summary: "let an ssh key log in to a server",
		args:    []row{sshKeyArg, sshServerArg},
		flags:   []flagHelp{{"--host-key <key|fingerprint>", "host key the server must have, whole or as SHA256:...; skips the question", ""}},
		notes: []note{
			para(
				"Shows the server's fingerprint, asks if it is the right server, then logs in once.",
				"The server is saved only if the login works.",
			),
			para(
				"Every sandbox that holds the key can use the server at once.",
				"Use the host name the sandbox will use. Another name or address of the same server is a server of its own.",
				"A sandbox with a network policy also needs a rule that allows the server and port.",
			),
		},
		examples: []string{
			"shard ssh-key allow web deploy@web-1.example.com",
			"shard ssh-key allow web deploy@web-2.example.com:2222",
			"shard ssh-key allow web deploy@web-1.example.com --host-key SHA256:...",
		},
	},
	"ssh-key disallow": {
		usage:    []string{"ssh-key disallow NAME USER@HOST[:PORT]"},
		summary:  "take a server off an ssh key",
		args:     []row{sshKeyArg, sshServerArg},
		notes:    []note{para("Ends the connections that sandboxes have open to the server with this key.")},
		examples: []string{"shard ssh-key disallow web deploy@web-2.example.com:2222"},
	},
	"ssh-key list": {
		usage:    []string{"ssh-key list [OPTIONS]"},
		summary:  "list ssh keys",
		flags:    []flagHelp{formatTableHelp},
		examples: []string{"shard ssh-key list", "shard ssh-key list --format json"},
	},
	"ssh-key show": {
		usage:    []string{"ssh-key show [OPTIONS] NAME"},
		summary:  "show an ssh key's public half, servers and sandboxes",
		args:     []row{sshKeyArg},
		flags:    []flagHelp{formatTableHelp},
		examples: []string{"shard ssh-key show web"},
	},
	"ssh-key remove": {
		usage:    []string{"ssh-key remove [OPTIONS] NAME"},
		summary:  "delete an ssh key",
		args:     []row{sshKeyArg},
		flags:    []flagHelp{{"--force", "delete the key even if a sandbox uses it, and end its connections", ""}},
		examples: []string{"shard ssh-key remove web"},
	},
	"ssh-key grant": {
		usage:   []string{"ssh-key grant SANDBOX NAME"},
		summary: "let a sandbox log in with an ssh key",
		args:    []row{sandboxArg, sshKeyArg},
		notes: []note{para(
			"Takes effect at once, even while the sandbox runs.",
			"One sandbox cannot hold two keys for the same user on the same server.",
		)},
		examples: []string{"shard ssh-key grant agent web"},
	},
	"ssh-key ungrant": {
		usage:    []string{"ssh-key ungrant SANDBOX NAME"},
		summary:  "take an ssh key off a sandbox",
		args:     []row{sandboxArg, sshKeyArg},
		notes:    []note{para("Takes effect at once and ends the connections the sandbox made with the key.")},
		examples: []string{"shard ssh-key ungrant agent web"},
	},
	"vpn": {
		usage:   []string{"vpn COMMAND [OPTIONS] [ARGS...]"},
		summary: "manage vpns and sandbox access to them",
		notes: []note{
			para(
				"A sandbox reaches a private network through a WireGuard or Tailscale connection on the host.",
				"It never gets the keys and needs no vpn client.",
			),
			para(
				"A vpn opens nothing by itself. The sandbox's policy must allow it, for example with 'vpn:office'.",
				"Only TCP connections that the sandbox opens, and lookups of the network's names, go through a vpn.",
			),
		},
		examples: []string{
			"shard vpn set --type wireguard office < office.conf",
			"shard policy create --allow vpn:office office-only",
			"shard create --name agent --vpn office --policy office-only alpine",
		},
	},
	"vpn set": {
		usage:   []string{"vpn set [OPTIONS] NAME"},
		summary: "store or replace a vpn",
		args:    []row{{"NAME", "vpn name; up to 64 lower-case letters, digits and hyphens"}},
		flags: []flagHelp{
			{"--type <type>", "wireguard or tailscale; required", ""},
			{"--hostname <name>", "device name in the tailnet; tailscale only", "shard-NAME"},
		},
		notes: []note{
			para("Reads a WireGuard config or a Tailscale auth key from input."),
			para(
				"Make a WireGuard key for this host alone. Two connections with one key cut each other off.",
				"Use a tagged Tailscale auth key. shard deletes the key once the device has joined.",
			),
			para("Sandboxes that hold the vpn keep it when you replace it. Their open connections through it end."),
		},
		examples: []string{
			"shard vpn set --type wireguard office < office.conf",
			"shard vpn set --type tailscale tailnet < auth-key",
		},
	},
	"vpn owner": {
		usage:   []string{"vpn owner NAME OWNER", "vpn owner --clear NAME"},
		summary: "say whose vpn it is",
		args:    []row{vpnArg, {"OWNER", "any id of yours; up to 64 letters, digits, '.', '_' and '-'"}},
		flags:   []flagHelp{{"--clear", "take the owner off", ""}},
		notes: []note{
			para(
				"Use it when one host serves several customers.",
				"All vpns of one owner share 32 lookups at once, so one customer's dead nameservers leave room for the others.",
				"A vpn without an owner has 32 of its own.",
			),
			para("Takes effect at once and ends no connection. The vpn keeps its owner when you replace it."),
		},
		examples: []string{"shard vpn owner office acme", "shard vpn owner --clear office"},
	},
	"vpn list": {
		usage:    []string{"vpn list [OPTIONS]"},
		summary:  "list vpns",
		flags:    []flagHelp{formatTableHelp},
		examples: []string{"shard vpn list", "shard vpn list --format json"},
	},
	"vpn show": {
		usage:    []string{"vpn show [OPTIONS] NAME"},
		summary:  "show a vpn's status, identity, routes and sandboxes",
		args:     []row{vpnArg},
		flags:    []flagHelp{formatTableHelp},
		examples: []string{"shard vpn show office"},
	},
	"vpn remove": {
		usage:    []string{"vpn remove [OPTIONS] NAME"},
		summary:  "delete a vpn",
		args:     []row{vpnArg},
		flags:    []flagHelp{{"--force", "delete the vpn even if a sandbox uses it, and end its connections", ""}},
		examples: []string{"shard vpn remove office"},
	},
	"vpn grant": {
		usage:   []string{"vpn grant SANDBOX NAME"},
		summary: "let a sandbox use a vpn",
		args:    []row{sandboxArg, vpnArg},
		notes: []note{para(
			"Takes effect at once, even while the sandbox runs. The sandbox's policy must allow the vpn too.",
			"One sandbox cannot hold two vpns with overlapping ranges, so it can hold one Tailscale vpn.",
		)},
		examples: []string{"shard vpn grant agent office"},
	},
	"vpn ungrant": {
		usage:    []string{"vpn ungrant SANDBOX NAME"},
		summary:  "take a vpn off a sandbox",
		args:     []row{sandboxArg, vpnArg},
		notes:    []note{para("Takes effect at once and ends the connections the sandbox has open through the vpn.")},
		examples: []string{"shard vpn ungrant agent office"},
	},
	"policy": {
		usage:   []string{"policy COMMAND [OPTIONS] [ARGS...]"},
		summary: "manage outbound network rules and view network logs",
	},
	"policy create": {
		usage:   []string{"policy create [OPTIONS] NAME"},
		summary: "store a network policy",
		args:    []row{{"NAME", "policy name; up to 64 lower-case letters, digits and hyphens"}},
		flags: []flagHelp{
			{"--allow <rule>", "allow matching traffic; repeatable", ""},
			{"--deny <rule>", "deny matching traffic; repeatable", ""},
		},
		notes: []note{
			para("The name starts with a letter or a digit."),
			para("Rules apply in the order given. The first match decides access.", "Traffic that no rule allows is denied."),
			{title: "Rules", lines: []string{
				"Use a destination with an optional protocol and ports:",
				"  DESTINATION [tcp|udp[:PORTS]]",
				"",
				"Destinations can be domains, IP addresses, network ranges, 'any' or 'dns'.",
				"'*.example.com' matches the names under example.com, not example.com itself.",
				"'suffix:example.com' matches example.com and every name under it.",
				"Ports can be numbers or ranges, separated by commas.",
				"Domain rules default to TCP ports 80 and 443.",
				"Other TCP ports, except 53, are matched through the sandbox's own DNS lookups.",
				"Domain rules also allow the DNS access needed to resolve their names.",
				"'vpn:NAME' matches everything a sandbox reaches through that vpn, over TCP.",
				"'vpn:NAME DESTINATION' matches one domain, address or range behind it.",
				"Use '--allow dns' to allow DNS explicitly. '--deny dns' is not supported.",
			}},
		},
		examples: []string{
			"shard policy create --allow api.example.com api-only",
			`shard policy create --allow "203.0.113.0/24 tcp:22" ssh-only`,
			`shard policy create --allow "vpn:office db.corp.internal tcp:5432" office-db`,
			`shard policy create --allow "suffix:supabase.co tcp:5432,6543" postgres`,
		},
	},
	"policy show": {
		usage:    []string{"policy show [OPTIONS] NAME"},
		summary:  "show a policy and the sandboxes that use it",
		args:     []row{policyArg},
		flags:    []flagHelp{formatJSONHelp},
		examples: []string{"shard policy show api-only", "shard policy show --format table api-only"},
	},
	"policy list": {
		usage:    []string{"policy list [OPTIONS]"},
		summary:  "list network policies",
		flags:    []flagHelp{formatTableHelp},
		examples: []string{"shard policy list", "shard policy list --format json"},
	},
	"policy remove": {
		usage:    []string{"policy remove NAME"},
		summary:  "delete an unused policy",
		about:    "Delete an unused network policy.",
		args:     []row{policyArg},
		notes:    []note{para("Detach the policy from its sandboxes before removal.")},
		examples: []string{"shard policy remove api-only"},
	},
	"policy attach": {
		usage:   []string{"policy attach SANDBOX POLICY"},
		summary: "assign a policy to a sandbox",
		about:   "Assign a network policy to a sandbox.",
		args:    []row{sandboxArg, {"POLICY", "policy name"}},
		notes: []note{para(
			"The sandbox must be created or stopped.",
			"The policy replaces any policy already assigned to the sandbox.",
		)},
		examples: []string{"shard policy attach web api-only"},
	},
	"policy detach": {
		usage:    []string{"policy detach SANDBOX"},
		summary:  "remove a sandbox's policy",
		about:    "Remove a sandbox's network policy.",
		args:     []row{sandboxArg},
		notes:    []note{para("The sandbox must be created or stopped.", "Secret access remains unchanged.", noPolicyLine)},
		examples: []string{"shard policy detach web"},
	},
	"policy logs": {
		usage:    []string{"policy logs [OPTIONS] SANDBOX"},
		summary:  "show network policy decisions for a sandbox",
		args:     []row{sandboxArg},
		flags:    []flagHelp{{"-f, --follow", "show new decisions as they occur", ""}},
		notes:    []note{para("Prints one JSON decision per line, with the destination and the rule responsible.")},
		examples: []string{"shard policy logs web", "shard policy logs --follow web"},
	},
	"daemon": {
		usage:   []string{"daemon [OPTIONS]", "daemon status [OPTIONS]"},
		summary: "start the daemon or show its status",
		flags: []flagHelp{
			{"--provider <name>", "sandbox provider: " + orList(daemon.Providers), ""},
			{"--timeout <duration>", "image download timeout", short(DefaultTimeout)},
			{"--insecure-registry <host>", "allow HTTP for a registry; repeatable", ""},
			{"--private-registry <host>", "let remote creates pull from a registry on a private address; repeatable", ""},
			{"--allowed-registry <host>", "limit remote creates to images on a registry; repeatable", ""},
			{"--log <path>", "daemon log file (macOS only)", ""},
			{"--storage-size <size>", "size of a new Firecracker data image", ""},
			{"--egress-allow-private <cidr>[,...]", "open a private range to policy rules that name it; repeatable", ""},
			{"--nameserver <ip>[,...]", "resolver for sandboxes and policy domains; repeatable", "1.1.1.1, 8.8.8.8"},
			{"--image-max-manifest-size <size>", "largest manifest or index a pull reads", shownBytes(daemon.DefaultImageLimits().Manifest)},
			{"--image-max-config-size <size>", "largest image config a pull reads", shownBytes(daemon.DefaultImageLimits().Config)},
			{"--image-max-download-size <size>", "most compressed bytes one image downloads", shownBytes(daemon.DefaultImageLimits().Download)},
			{"--image-max-unpacked-size <size>", "most bytes one image unpacks to", shownBytes(daemon.DefaultImageLimits().Unpacked)},
			{"--image-max-file-size <size>", "largest file in an image", shownBytes(daemon.DefaultImageLimits().File)},
			{"--image-max-file-count <n>", "most files, directories and links in an image", strconv.FormatInt(daemon.DefaultImageLimits().Files, 10)},
			{"--max-forward-conns <n>", "connections all port forwards hold at once", strconv.Itoa(daemon.DefaultForwardLimits().MaxConns)},
			{"--max-forward-conns-per-port <n>", "connections one forwarded host port holds at once", strconv.Itoa(daemon.DefaultForwardLimits().MaxConnsPerPort)},
			{"--forward-idle-timeout <duration>", "close a forwarded connection that carries no byte for this long", "off"},
			{"--max-execs <n>", "execs run at once across all sandboxes; file operations have a pool of the same size", strconv.FormatInt(daemon.DefaultExecLimits().Execs, 10)},
			{"--max-execs-per-sandbox <n>", "execs one sandbox runs at once; file operations have a pool of the same size", strconv.FormatInt(daemon.DefaultExecLimits().ExecsPerSandbox, 10)},
			{"--exec-output-budget <size>", "output that exited execs keep, across all sandboxes", shownBytes(daemon.DefaultExecLimits().ExecOutput)},
			{"--max-log-followers <n>", "log follows open at once, across all sandboxes", strconv.FormatInt(daemon.DefaultExecLimits().Followers, 10)},
			{"--max-log-followers-per-sandbox <n>", "log follows one sandbox has open at once", strconv.FormatInt(daemon.DefaultExecLimits().FollowersPerSandbox, 10)},
			{"--snapshot-max-total-size <size>", "most host disk all snapshots take together", shownBytes(daemon.DefaultSnapshotBudget)},
			{"--autostart-workers <n>", "sandboxes a daemon start brings back at once; 1 starts them one by one", fmt.Sprintf("one per CPU, at most %d", daemon.DefaultAutostartWorkers)},
		},
		notes: []note{
			para(
				"The daemon manages local sandboxes and stays active until stopped.",
				"An existing data directory must use its original provider.",
				"Use 'shard info' to see the default provider for this host.",
				"A new Firecracker data image takes half the free space, at most 100GiB, unless --storage-size sets it. An existing one keeps its size, and the daemon refuses any other --storage-size.",
				"A snapshot create counts its source's disk bound against --snapshot-max-total-size and is refused if that could pass it; shard never removes a snapshot to make room.",
			),
			para(
				"A forwarded connection past --max-forward-conns or --max-forward-conns-per-port is closed as it arrives; open ones are untouched.",
				"Forwarded connections that sit quiet stay open unless --forward-idle-timeout is set.",
			),
			para(
				"Sandboxes never reach private ranges by default.",
				"--egress-allow-private opens a range only to sandboxes whose policy allows it by address or host name; the any group, 0.0.0.0/0 and * never open it.",
				"Loopback, link-local (cloud metadata), the sandbox subnet and the host's own addresses stay blocked.",
				"With a private --nameserver, sandboxes resolve through the daemon.",
			),
			para(
				"A pull stops at the first --image-max cap the image passes, and leaves nothing of it on disk.",
				"The unpacked size and the file count add up every layer, before a later layer deletes or replaces a file.",
				"The file count also caps the length of every path together, at 256 bytes a file.",
			),
			para(
				"A create through shard serve never pulls from a private address: loopback, RFC 1918, link-local, 100.64.0.0/10, unique-local or multicast.",
				"The check runs on every connection the pull makes, including token servers and redirects.",
				"--private-registry opens one host to it, a host:port only that port; an --insecure-registry host is open too.",
				"--allowed-registry limits those creates to images on the registries it names, and docker.io covers index.docker.io and registry-1.docker.io.",
				"A create on the daemon host itself pulls from any registry.",
			),
			para(
				"An exec or a log follow past its cap answers 429 and names the flag that sets it; nothing running is ended to make room.",
				"Once exited execs keep more output than --exec-output-budget, the oldest is dropped as if deleted; one created to be attached keeps its output for a minute or until that attach.",
				"Output a process the command left behind keeps open is cut 2s after the last byte moved, and stderr says so.",
			),
			noRemoteNote,
		},
		examples: []string{"shard daemon", "shard daemon --provider gvisor", "shard daemon --egress-allow-private 10.20.0.0/16 --nameserver 10.20.0.2"},
	},
	"daemon status": {
		usage:    []string{"daemon status [OPTIONS]"},
		summary:  "show daemon status",
		flags:    []flagHelp{formatTableHelp},
		notes:    []note{para("Shows the version, provider, process details and background tasks."), hostOnlyNote},
		examples: []string{"shard daemon status", "shard daemon status --format json"},
	},
	"daemon park": {
		usage:   []string{"daemon park"},
		summary: "stop every sandbox for a host shutdown",
		notes: []note{
			para("shard-shutdown.service runs this as the host goes down. Outside a queued reboot, poweroff, halt or kexec it does nothing."),
			para("Each running sandbox gets 5 seconds after SIGTERM, then SIGKILL, and lets go of its runtime, cgroup and mounts. Its files stay."),
			para("The daemon start after the reboot brings back each sandbox with a process under --restart always, or unless-stopped",
				"that no kill ended. A sandbox with no such process stays stopped: start it with shard start."),
			para("Once parked, the daemon refuses every start, create, resume and fork until it restarts.",
				"After a cancelled shutdown, systemctl restart shard shard-shutdown brings the same sandboxes back and arms the unit again."),
			hostOnlyNote,
		},
		examples: []string{"shard daemon park"},
	},
	"setup": {
		usage:   []string{"setup [OPTIONS]"},
		summary: "configure a local sandbox host or a remote connection",
		about:   "Set up shard on this machine or connect to a remote server.",
		intro:   []string{"Run without options to start the interactive wizard.", "For automated setup, specify the choices below."},
		flags: []flagHelp{
			{"--local", "set up this machine to run sandboxes", ""},
			{"--remote <url>", "connect to a remote shard server", ""},
			{"--provider <name>", "firecracker, gvisor, sysbox, runc or vz", ""},
			{"--start-at-boot <true|false>", "start the daemon at boot", ""},
			{"--storage-size <size>", "space to reserve for Firecracker sandbox disks", ""},
			{"--http-api <true|false>", "set up the HTTP API as a background service", "false"},
			{"--listen <address>", "address of the HTTP API", serve.DefaultListen},
			{"--replace-api-key", "replace the existing API key of the HTTP API", ""},
			{"--save", "save the remote connection", ""},
			{"-y, --yes", "apply changes without confirmation", ""},
		},
		notes: []note{
			{title: "Remote authentication", lines: []string{"Set " + client.APIKeyEnv + ". Do not pass the key as a command argument."}},
			{title: "Storage size", lines: []string{
				"Without XFS or Btrfs, Firecracker keeps sandbox disks in one XFS image.",
				"The daemon reserves it whole when it starts, and keeps 10GiB for the host.",
				"The default is half the available space, at most 100GiB. The minimum is 10GiB.",
				"Sizes take KiB, MiB, GiB, KB, MB or GB, as --disk does.",
				"Setup does not resize an existing image. Other providers refuse the option.",
			}},
			{title: "HTTP API", lines: []string{
				"The HTTP API serves plain HTTP. Setup does not configure HTTPS.",
				serve.DefaultListen + " accepts connections only from this machine.",
				"Reach it through an SSH tunnel or an HTTPS proxy.",
				"A VPN address permits direct access through that private network.",
				"Setup saves the API key in a protected file and shows the file, not the key.",
				"A repeated setup keeps the key. Pass --replace-api-key to replace it.",
				"On an existing installation, --http-api true sets up or changes the HTTP API.",
				"API requests fail when the daemon is stopped.",
			}},
			{title: "Exit codes", rows: []row{
				{"0", "setup finished, or there was nothing to do"},
				{"1", "a check or a step failed, an option was refused, the confirmation was declined, or setup found a manual installation"},
				{"130", "Ctrl+C left setup; the steps done so far stay in place"},
			}},
		},
		examples: []string{
			"shard setup",
			"shard setup --local --provider gvisor --start-at-boot=true -y",
			"shard setup --local --provider firecracker --start-at-boot=true --storage-size 50GiB -y",
			"shard setup --local --provider gvisor --http-api=true --listen 100.64.0.5:7850 -y",
			"shard setup --remote https://shard.example.com --save -y",
		},
		spaced: true,
	},
	"capabilities": {
		usage:   []string{"capabilities [OPTIONS]"},
		summary: "show the lifecycle verbs, swap and disk grow the server supports",
		about:   "Show sandbox lifecycle capabilities supported by the connected shard server.",
		flags:   []flagHelp{formatTableHelp},
		notes: []note{para(
			"Lists all ten verbs, swap and disk grow, each true or false for the server's provider.",
			"Token scopes and sandbox states never change the answer.",
		)},
		examples: []string{"shard capabilities", "shard capabilities --format json"},
	},
	"info": {
		usage:   []string{"info [OPTIONS]"},
		summary: "show the provider a daemon would use on this host, and why",
		flags:   []flagHelp{formatTableHelp},
		notes: []note{
			para(
				"Works without an active daemon.",
				"Use 'shard daemon status' to see the provider the current daemon uses.",
			),
			hostOnlyNote,
		},
		examples: []string{"shard info", "shard info --format json"},
	},
	"serve": {
		usage:   []string{"serve [OPTIONS]"},
		summary: "start an HTTP API server with token authentication",
		flags: []flagHelp{
			{"--listen <address>", "listen address", serve.DefaultListen},
			signingKeyHelp,
			{"--trusted-proxy <ip|cidr>[,...]", "proxy that sends a PROXY protocol header; repeatable", ""},
			{"--max-connections <n>", "authorized connections held open at once, across all tokens", strconv.Itoa(serve.DefaultConnections)},
			{"--max-connections-per-token <n>", "authorized connections one token holds open at once", strconv.Itoa(serve.DefaultConnectionsPerToken)},
		},
		notes: []note{
			para("The local daemon must be active.", "Use 'shard tokens mint' to create API keys."),
			para("A connection past either cap gets 429 connection_limit.", "Both caps stay under half of what the file descriptor limit carries."),
			para("Use an HTTPS proxy or tunnel for public access.", "HTTP is suitable for local access or an encrypted VPN."),
			para(
				"Each client may hold 32 connections that have not yet sent a valid token.",
				"Behind a proxy, every client is the proxy's address unless the proxy sends a PROXY protocol header, v1 or v2, and --trusted-proxy names it.",
				"Every connection from a trusted address must open with that header, so a direct request from it gets 400.",
			),
			signingKeyNote,
			noRemoteNote,
		},
		examples: []string{"shard serve"},
	},
	"tokens": {
		usage:   []string{"tokens COMMAND [OPTIONS] [ARGS...]"},
		summary: "create, list and revoke API keys",
		notes: []note{para(
			"mint, list and revoke run only on the daemon host and refuse --remote.",
			"scopes follows --remote and "+client.RemoteEnv+".",
		)},
	},
	"tokens mint": {
		usage:   []string{"tokens mint [OPTIONS]"},
		summary: "create an API key",
		flags: []flagHelp{
			{"--name <name>", "token owner or purpose; required", ""},
			{"--duration <duration>", "token lifetime; default no expiry", ""},
			{"--scopes <list>", "permissions, separated by commas; default all permissions", ""},
			signingKeyHelp,
			formatJSONHelp,
		},
		notes: []note{
			para("Use 'shard tokens scopes' to list available scopes."),
			signingKeyNote,
			para("The response includes the API key.", "Use its 'token' value as "+client.APIKeyEnv+"."),
			hostOnlyNote,
		},
		examples: []string{
			"shard tokens mint --name build-agent --duration 24h",
			"shard tokens mint --name reader --duration 24h --scopes sandbox:read",
		},
	},
	"tokens list": {
		usage:   []string{"tokens list [OPTIONS]"},
		summary: "list API keys and their status",
		flags:   []flagHelp{registryKeyHelp, formatTableHelp},
		notes: []note{
			para(
				"Table columns: ID, NAME, ISSUED, EXPIRES, SCOPES and STATUS.",
				"Does not create a signing key.",
			),
			hostOnlyNote,
		},
		examples: []string{"shard tokens list", "shard tokens list --format json"},
	},
	"tokens revoke": {
		usage:   []string{"tokens revoke [OPTIONS] TOKEN", "tokens revoke [OPTIONS] --name NAME"},
		summary: "revoke an API key",
		args:    []row{{"TOKEN", "token ID from 'shard tokens list'"}},
		flags: []flagHelp{
			{"--name <name>", "revoke all tokens with this name", ""},
			registryKeyHelp,
		},
		notes:    []note{para("Revoked tokens are rejected on subsequent requests."), hostOnlyNote},
		examples: []string{"shard tokens revoke 0123456789abcdef", "shard tokens revoke --name build-agent"},
	},
	"tokens scopes": {
		usage:    []string{"tokens scopes [OPTIONS]"},
		summary:  "list available token scopes",
		flags:    []flagHelp{formatTableHelp},
		examples: []string{"shard tokens scopes", "shard tokens scopes --format json"},
	},
	"version": {
		usage:    []string{"version [OPTIONS]"},
		summary:  "show the client and daemon versions",
		flags:    []flagHelp{formatTableHelp},
		notes:    []note{para("Use 'shard --version' to show only the client version.")},
		examples: []string{"shard version", "shard version --format json"},
	},
}

// helpText renders the help of one key, usage first, so every help starts the same way.
func helpText(key string) string {
	h := helps[key]
	cmd, isCommand := lookup(key)

	usage := make([]string, 0, len(h.usage))
	for i, line := range h.usage {
		lead := "       shard "
		if i == 0 {
			lead = "Usage: shard "
		}
		usage = append(usage, lead+line)
	}
	sections := []string{strings.Join(usage, "\n"), wrap("", 0, h.opening())}
	if len(h.intro) > 0 {
		sections = append(sections, wrapLines("", 0, h.intro))
	}

	if key == "" {
		sections = append(sections, topLevel()...)
	}
	if len(cmd.subs) > 0 {
		sections = append(sections, "Commands:\n"+columns(subRows(cmd)))
	}
	if len(h.args) > 0 {
		sections = append(sections, "Arguments:\n"+columns(h.args))
	}
	if len(h.flags) > 0 {
		heading := "Options:\n"
		if key == "" {
			heading = "Global options:\n"
		}
		sections = append(sections, heading+columns(flagRows(h.flags)))
	}
	if len(h.env) > 0 {
		sections = append(sections, "Environment variables:\n"+columns(h.env))
	}
	for _, n := range h.notes {
		sections = append(sections, n.render())
	}
	if key == "" || isCommand && cmd.run == nil {
		sections = append(sections, wrap("", 0, "Run '"+strings.Join(strings.Fields("shard "+key+" COMMAND --help"), " ")+"' for options and examples."))
	}
	if len(h.examples) > 0 {
		heading := "Examples:\n  "
		if len(h.examples) == 1 {
			heading = "Example:\n  "
		}
		between := "\n  "
		if h.spaced {
			between = "\n\n  "
		}
		sections = append(sections, heading+strings.Join(h.examples, between))
	}

	return strings.Join(sections, "\n\n")
}

// opening is the sentence a help starts with: its about, or else its summary as a sentence.
func (h verbHelp) opening() string {
	if h.about != "" {
		return h.about
	}
	first, size := utf8.DecodeRuneInString(h.summary)

	return string(unicode.ToUpper(first)) + h.summary[size:] + "."
}

// topLevel is the verb groups, one line per verb or noun with its summary.
func topLevel() []string {
	var all []row
	groups := make([][]row, 0, len(verbGroups))
	for _, group := range verbGroups {
		var rows []row
		for _, name := range group.verbs {
			rows = append(rows, row{name, helps[name].summary})
		}
		groups = append(groups, rows)
		all = append(all, rows...)
	}

	// One width for every group, so the summaries line up down the whole screen.
	width := widest(all)
	sections := make([]string, 0, len(verbGroups))
	for i, group := range verbGroups {
		sections = append(sections, group.title+":\n"+table(groups[i], width))
	}

	return sections
}

func subRows(cmd command) []row {
	rows := make([]row, 0, len(cmd.subs))
	for _, sub := range cmd.subs {
		rows = append(rows, row{sub.name, helps[cmd.name+" "+sub.name].summary})
	}

	return rows
}

// render prints a paragraph as it stands, or a titled note indented under its title, the table before the lines.
func (n note) render() string {
	if n.title == "" {
		return wrapLines("", 0, n.lines)
	}

	var parts []string
	if len(n.rows) > 0 {
		parts = append(parts, columns(n.rows))
	}
	if len(n.lines) > 0 {
		parts = append(parts, wrapLines("  ", 2, n.lines))
	}

	return n.title + ":\n" + strings.Join(parts, "\n\n")
}

func flagRows(flags []flagHelp) []row {
	rows := make([]row, 0, len(flags))
	for _, f := range flags {
		text := f.text
		if f.def != "" {
			text += " (default " + f.def + ")"
		}
		rows = append(rows, row{f.spell, text})
	}

	return rows
}

func columns(rows []row) string { return table(rows, widest(rows)) }

// table lays rows out in two columns, the text wrapped under its own column so no line passes the width.
func table(rows []row, width int) string {
	lines := make([]string, 0, len(rows))
	for _, r := range rows {
		lead := "  " + r.left + strings.Repeat(" ", width-len(r.left)) + "  "
		lines = append(lines, wrap(lead, len(lead), r.text))
	}

	return strings.Join(lines, "\n")
}

func widest(rows []row) int {
	width := 0
	for _, r := range rows {
		width = max(width, len(r.left))
	}

	return width
}

// wrap wraps each line of text on its own, so a newline in it starts a line indented by indent.
func wrap(lead string, indent int, text string) string {
	var lines []string
	for i, part := range strings.Split(text, "\n") {
		if i > 0 {
			lead = strings.Repeat(" ", indent)
		}
		lines = append(lines, wrapLine(lead, indent, part))
	}

	return strings.Join(lines, "\n")
}

// wrapLine appends text to lead a word at a time, and starts a line indented by indent wherever the next word would pass the width.
func wrapLine(lead string, indent int, text string) string {
	var lines []string
	line, empty := lead, true
	for word := range strings.FieldsSeq(text) {
		if !empty && len(line)+1+len(word) > helpWidth {
			lines = append(lines, line)
			line, empty = strings.Repeat(" ", indent), true
		}
		if !empty {
			line += " "
		}
		line += word
		empty = false
	}

	return strings.Join(append(lines, line), "\n")
}

// wrapLines wraps each line on its own after lead and the indent the line starts with, and keeps an empty line empty.
func wrapLines(lead string, indent int, lines []string) string {
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		text := strings.TrimLeft(line, " ")
		if text == "" {
			out = append(out, "")

			continue
		}
		pad := line[:len(line)-len(text)]
		out = append(out, wrap(lead+pad, indent+len(pad), text))
	}

	return strings.Join(out, "\n")
}

// flagName is the name a spelled flag parses as: --memory <size> is memory, and -f, --follow is follow.
func flagName(spell string) string {
	name, _, _ := strings.Cut(strings.TrimLeft(longSpell(spell), "-"), " ")

	return name
}

// placeholder is what a spelled flag takes after its name, as <size>, or nothing for a bool.
func placeholder(spell string) string {
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimLeft(longSpell(spell), "-"), flagName(spell)))
}

// longSpell drops the alias a spell leads with, so -f, --follow reads as --follow.
func longSpell(spell string) string {
	if _, long, ok := strings.Cut(spell, ", "); ok {
		return long
	}

	return spell
}

// dashed spells a flag name the way the help does: one dash for a single letter, two for a word.
func dashed(name string) string {
	if len(name) == 1 {
		return "-" + name
	}

	return "--" + name
}

// orList joins words as a sentence does: a, b or c.
func orList(words []string) string {
	if len(words) < 2 {
		return strings.Join(words, "")
	}

	return strings.Join(words[:len(words)-1], ", ") + " or " + words[len(words)-1]
}

// andList joins words as a sentence does: a, b and c.
func andList(words []string) string {
	if len(words) < 2 {
		return strings.Join(words, "")
	}

	return strings.Join(words[:len(words)-1], ", ") + " and " + words[len(words)-1]
}

// seconds spells a count of seconds the way a duration flag takes it.
func seconds(n int) string { return short(time.Duration(n) * time.Second) }

// shownBytes writes a whole-MiB byte count the way a size flag takes it.
func shownBytes(n int64) string { return size.Format(n / size.MiB) }

// short spells a duration as 30s, 10m or 1h, where Go's own String says 1h0m0s.
func short(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}

	return s
}
