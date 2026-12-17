package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/presmihaylov/shard/pkg/pty"
	"github.com/presmihaylov/shard/services/client"
	"github.com/presmihaylov/shard/services/sandbox"
)

// maxSecretBytes bounds what set reads, so a stray redirect of a disk image does not become a secret.
const maxSecretBytes = 64 << 10

// secretSetOptions is one parsed shard secret set invocation.
type secretSetOptions struct {
	name         string
	destinations []string
	// anyDestination is the explicit opt-in to every host, which a bare * never is.
	anyDestination bool
	// placeholder overrides the default; empty leaves the default, or the stored one on a rotation.
	placeholder string
	// value is what followed the name, and hasValue tells an empty one from none at all.
	value    string
	hasValue bool
}

// valueOnArgv says the value followed the name, which is the one way that puts it in the process list.
func (o secretSetOptions) valueOnArgv() bool { return o.hasValue && o.value != "-" }

// cautionOnArgv is printed once, exactly, when the value came from argv: ps showed it while the command ran.
const cautionOnArgv = "caution: the value was on the command line and visible in the process list while the command ran; pipe it on stdin next time"

func (a App) secretSet(ctx context.Context, args []string) error {
	opts, err := parseSecretSet(args)
	if err != nil {
		return err
	}

	// Before the value is read, so a bad remote fails before the prompt asks for a secret.
	c, err := a.client()
	if err != nil {
		return err
	}

	value, err := a.secretValue(ctx, opts)
	if err != nil {
		return err
	}

	// The caution is about what ps saw while the command ran, and a refusal does not un-see it.
	if opts.valueOnArgv() && a.Err != nil {
		fmt.Fprintln(a.Err, cautionOnArgv)
	}

	sec, err := c.SetSecret(ctx, opts.name, sandbox.SecretRequest{Value: value, Destinations: opts.destinations, AnyDestination: opts.anyDestination, Placeholder: opts.placeholder})
	if err != nil {
		return err
	}

	return a.print(sec.Name)
}

// secretValue takes the value after the name, on stdin or from an echo-off prompt; a stop signal ends a stdin that never closes.
func (a App) secretValue(ctx context.Context, opts secretSetOptions) (string, error) {
	if opts.valueOnArgv() {
		return opts.value, nil
	}

	if opts.value == "-" || !pty.IsTerminal(a.stdin()) {
		return readSecretValue(pty.Input(ctx, a.stdin()))
	}

	return a.promptSecretValue(ctx, opts.name)
}

// promptSecretValue asks the terminal with the echo off, so the value lands in no history and on no screen.
func (a App) promptSecretValue(ctx context.Context, name string) (string, error) {
	if a.Err != nil {
		fmt.Fprintf(a.Err, "value for %s: ", name)
	}

	blob, err := pty.ReadPassword(ctx, a.stdin())
	if a.Err != nil {
		fmt.Fprintln(a.Err)
	}
	if err != nil {
		return "", fmt.Errorf("read the secret value from the terminal: %w", err)
	}

	value := string(blob)
	if value == "" {
		return "", fmt.Errorf("the secret value of %s is empty", name)
	}

	return value, nil
}

// readSecretValue takes the whole of stdin less one trailing newline, which is what echo and a
// heredoc add and no secret carries. A second newline stays: it is then part of the value.
func readSecretValue(in io.Reader) (string, error) {
	blob, err := io.ReadAll(io.LimitReader(in, maxSecretBytes+1))
	if err != nil {
		return "", fmt.Errorf("read the secret value from stdin: %w", err)
	}
	if len(blob) > maxSecretBytes {
		return "", fmt.Errorf("the secret value is longer than %d bytes; store a value of at most %d bytes", maxSecretBytes, maxSecretBytes)
	}

	value := strings.TrimSuffix(string(blob), "\n")
	if value == "" {
		return "", errors.New("the secret value is empty: pipe it into stdin, as in printf '%s' \"$TOKEN\" | shard secret set --destination <host> NAME")
	}

	return value, nil
}

func parseSecretSet(args []string) (secretSetOptions, error) {
	var opts secretSetOptions

	flags := newFlags("secret set")
	flags.Var((*hostList)(&opts.destinations), "destination", "")
	flags.Var((*hostList)(&opts.destinations), "dest", "")
	flags.BoolVar(&opts.anyDestination, "any-destination", false, "")
	flags.StringVar(&opts.placeholder, "placeholder", "", "")

	if err := parseVerb(flags, args); err != nil {
		return secretSetOptions{}, err
	}

	rest := flags.Args()
	guarded := endsOnDoubleDash(args, flags)
	// The flags stop at the name, so the -- that guards a value starting with - is still among the arguments.
	if len(rest) == 3 && rest[1] == "--" {
		rest, guarded = []string{rest[0], rest[2]}, true
	}
	if len(rest) == 0 {
		return secretSetOptions{}, errors.New("secret set takes a name and an optional value, got none")
	}
	if opts.anyDestination && len(opts.destinations) != 0 {
		return secretSetOptions{}, errors.New("secret set takes --destination or --any-destination, not both")
	}
	// A value that starts with - needs a -- before it, so --placeholder=x after the name is refused, never stored.
	if strings.HasPrefix(rest[0], "-") || (!guarded && slices.ContainsFunc(rest[1:], misplacedFlag)) {
		return secretSetOptions{}, errors.New("secret set takes its flags before the name: shard secret set --destination <host> | --any-destination [--placeholder <string>] NAME [VALUE], with -- before a value that starts with -")
	}
	if len(rest) > 2 {
		// A count, never the arguments: one of them is the secret value.
		return secretSetOptions{}, fmt.Errorf("secret set takes a name and an optional value, got %d arguments", len(rest))
	}

	opts.name = rest[0]
	// A mistyped set hands the value as the name, so it is refused here and never reaches the socket.
	if err := sandbox.ValidSecretName(opts.name); err != nil {
		return secretSetOptions{}, err
	}
	if len(rest) == 2 {
		opts.value, opts.hasValue = rest[1], true
	}

	return opts, nil
}

// misplacedFlag is an argument after the name that reads as a flag; a lone - is the stdin value.
func misplacedFlag(arg string) bool { return arg != "-" && strings.HasPrefix(arg, "-") }

// endsOnDoubleDash says the flags ended on a --, not on the name; a -- that is a flag's value does not count.
func endsOnDoubleDash(args []string, flags *flag.FlagSet) bool {
	for at := 0; at < len(args); at++ {
		arg := args[at]
		if arg == "--" {
			return true
		}
		if arg == "-" || !strings.HasPrefix(arg, "-") {
			return false
		}

		name, _, inline := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		f := flags.Lookup(name)
		if f == nil || inline {
			continue
		}
		if boolean, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && boolean.IsBoolFlag() {
			continue
		}
		at++
	}

	return false
}

func (a App) secretList(ctx context.Context, args []string) error {
	rest, format, err := parseFormatArgs("secret list", args, formatTable)
	if err != nil {
		return err
	}
	if len(rest) != 0 {
		return fmt.Errorf("secret list takes no arguments, got %s", gotArgs(rest))
	}
	c, err := a.client()
	if err != nil {
		return err
	}

	result, err := c.ListSecrets(ctx)
	if err != nil {
		return err
	}

	if err := writeSecrets(a.Out, format, result); err != nil {
		return err
	}

	// The readable secrets are listed before the error, so one broken file does not hide the rest.
	if len(result.Warnings) != 0 {
		return errors.New(strings.Join(result.Warnings, "; "))
	}

	return nil
}

func writeSecrets(w io.Writer, format outputFormat, result client.SecretsResult) error {
	if format == formatJSON {
		return writeJSON(w, nonNil(result.Secrets))
	}

	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	fmt.Fprintln(tw, "NAME\tDESTINATIONS\tPLACEHOLDER\tUPDATED")

	for _, sec := range result.Secrets {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", sec.Name, destinationsOf(sec), sec.Placeholder, humanAge(sec.UpdatedAt))
	}

	if err := tw.Flush(); err != nil {
		return fmt.Errorf("write the output: %w", err)
	}

	return nil
}

// anyDestinationText is how a list shows a secret that goes to every host, so it never reads as a wildcard rule.
const anyDestinationText = "* (any)"

func destinationsOf(sec client.Secret) string {
	if sec.AnyDestination {
		return anyDestinationText
	}

	return strings.Join(sec.Destinations, ",")
}

// secretRemoveOptions is one parsed shard secret remove invocation.
type secretRemoveOptions struct {
	name  string
	force bool
}

func (a App) secretRemove(ctx context.Context, args []string) error {
	opts, err := parseSecretRemove(args)
	if err != nil {
		return err
	}

	c, err := a.client()
	if err != nil {
		return err
	}

	if err := c.RemoveSecret(ctx, opts.name, opts.force); err != nil {
		return err
	}

	return a.print(opts.name)
}

func parseSecretRemove(args []string) (secretRemoveOptions, error) {
	var opts secretRemoveOptions

	flags := newFlags("secret remove")
	flags.BoolVar(&opts.force, "force", false, "")

	if err := parseVerb(flags, args); err != nil {
		return secretRemoveOptions{}, err
	}

	rest := flags.Args()
	if slices.ContainsFunc(rest, func(s string) bool { return strings.HasPrefix(s, "-") }) {
		return secretRemoveOptions{}, errors.New("secret remove takes its flags before the name: shard secret remove --force NAME")
	}
	if len(rest) != 1 {
		return secretRemoveOptions{}, fmt.Errorf("secret remove takes one name, got %s", gotArgs(rest))
	}

	opts.name = rest[0]

	return opts, nil
}

// secretGrant hands a sandbox that already exists the placeholder a create with --secret would have given it.
func (a App) secretGrant(ctx context.Context, args []string) error {
	ref, name, err := parseGrant("grant", args)
	if err != nil {
		return err
	}

	c, err := a.client()
	if err != nil {
		return err
	}

	sb, err := c.GrantSecret(ctx, ref, name)
	if err != nil {
		return err
	}

	return a.print(sb.ID)
}

func (a App) secretUngrant(ctx context.Context, args []string) error {
	ref, name, err := parseGrant("ungrant", args)
	if err != nil {
		return err
	}

	c, err := a.client()
	if err != nil {
		return err
	}

	sb, err := c.UngrantSecret(ctx, ref, name)
	if err != nil {
		return err
	}

	return a.print(sb.ID)
}

func parseGrant(verb string, args []string) (string, string, error) {
	rest, err := parseArgs("secret "+verb, args)
	if err != nil {
		return "", "", err
	}
	// A sandbox name may start with -, after a --, but a secret name never does: one that seems to is a flag after the sandbox.
	if len(rest) > 1 && strings.HasPrefix(rest[1], "-") {
		return "", "", fmt.Errorf("secret %s takes no flags: shard secret %s SANDBOX NAME", verb, verb)
	}
	if len(rest) != 2 {
		return "", "", fmt.Errorf("secret %s takes a sandbox and a secret name, got %s", verb, gotArgs(rest))
	}

	return rest[0], rest[1], nil
}
