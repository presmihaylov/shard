package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/presmihaylov/shard/pkg/pty"
	"github.com/presmihaylov/shard/pkg/term"
	"github.com/presmihaylov/shard/services/client"
	"github.com/presmihaylov/shard/services/sandbox"
)

// sshKeyCreate makes a key on the host and prints the half that goes on the servers.
func (a App) sshKeyCreate(ctx context.Context, args []string) error {
	name, err := parseSSHKeyName("create", args)
	if err != nil {
		return err
	}
	c, err := a.client()
	if err != nil {
		return err
	}
	key, err := c.CreateSSHKey(ctx, name)
	if err != nil {
		return err
	}

	return a.print(key.PublicKey)
}

func parseSSHKeyName(verb string, args []string) (string, error) {
	flags := newFlags("ssh-key " + verb)
	if err := parseVerb(flags, args); err != nil {
		return "", err
	}
	if flags.NArg() != 1 {
		return "", fmt.Errorf("ssh-key %s takes one name, got %s", verb, gotArgs(flags.Args()))
	}

	return flags.Arg(0), sandbox.ValidSSHKeyName(flags.Arg(0))
}

// parseForcedSSHKeyName is parseSSHKeyName for a verb with --force, which goes before the name as every flag does.
func parseForcedSSHKeyName(verb string, args []string) (string, bool, error) {
	flags := newFlags("ssh-key " + verb)
	force := flags.Bool("force", false, "")
	if err := parseVerb(flags, args); err != nil {
		return "", false, err
	}
	if slices.ContainsFunc(flags.Args(), func(s string) bool { return strings.HasPrefix(s, "-") }) {
		return "", false, fmt.Errorf("ssh-key %s takes its flags before the name: shard ssh-key %s --force NAME", verb, verb)
	}
	if flags.NArg() != 1 {
		return "", false, fmt.Errorf("ssh-key %s takes one name, got %s", verb, gotArgs(flags.Args()))
	}

	return flags.Arg(0), *force, sandbox.ValidSSHKeyName(flags.Arg(0))
}

// sshKeySet reads the key from stdin only: an argument would show it in the process list.
func (a App) sshKeySet(ctx context.Context, args []string) error {
	name, force, err := parseForcedSSHKeyName("set", args)
	if err != nil {
		return err
	}
	c, err := a.client()
	if err != nil {
		return err
	}
	if pty.IsTerminal(a.stdin()) {
		return fmt.Errorf("ssh-key set reads the private key from input: shard ssh-key set %s < key.pem", name)
	}
	private, err := readPrivateKey(pty.Input(ctx, a.stdin()))
	if err != nil {
		return err
	}
	key, err := c.SetSSHKey(ctx, name, sandbox.SSHKeyRequest{PrivateKey: private, Force: force})
	if err != nil {
		return err
	}

	return a.print(key.Name)
}

func readPrivateKey(in io.Reader) (string, error) {
	blob, err := io.ReadAll(io.LimitReader(in, maxSecretBytes+1))
	if err != nil {
		return "", fmt.Errorf("read the private key from input: %w", err)
	}
	if len(blob) > maxSecretBytes {
		return "", fmt.Errorf("the input is longer than %d bytes, and no private key is", maxSecretBytes)
	}
	if strings.TrimSpace(string(blob)) == "" {
		return "", errors.New("the input is empty: shard ssh-key set NAME < key.pem")
	}

	return string(blob), nil
}

// sshKeyAllow shows who the server says it is before it logs in, unless --host-key says who it must be.
func (a App) sshKeyAllow(ctx context.Context, args []string) error {
	flags := newFlags("ssh-key allow")
	hostKey := flags.String("host-key", "", "")
	name, login, err := parseSSHServer("allow", flags, args)
	if err != nil {
		return err
	}
	c, err := a.client()
	if err != nil {
		return err
	}
	key, err := c.SSHKey(ctx, name)
	if err != nil {
		return err
	}

	if *hostKey == "" {
		scanned, err := c.ScanSSHHost(ctx, sandbox.SSHHostRequest{Host: login.Host, Port: login.Port})
		if err != nil {
			return err
		}
		if err := a.askHostKey(ctx, key, login, scanned); err != nil {
			return err
		}
		*hostKey = scanned.HostKey
	}

	if _, err := c.AllowSSHServer(ctx, name, sandbox.SSHServerRequest{SSHLogin: login, HostKey: *hostKey}); err != nil {
		return err
	}

	return a.print(serverText(login.User, login.Host, login.Port))
}

// parseSSHServer takes a key name and a server; the flags may follow both, which is how --host-key reads best.
func parseSSHServer(verb string, flags *flag.FlagSet, args []string) (string, sandbox.SSHLogin, error) {
	if err := parseVerb(flags, args); err != nil {
		return "", sandbox.SSHLogin{}, err
	}
	given := flags.Args()
	if len(given) > 2 {
		if err := parseVerb(flags, given[2:]); err != nil {
			return "", sandbox.SSHLogin{}, err
		}
	}
	if len(given) < 2 || (len(given) > 2 && flags.NArg() != 0) {
		return "", sandbox.SSHLogin{}, fmt.Errorf("ssh-key %s takes a key name and a server, got %s", verb, gotArgs(given))
	}
	if err := sandbox.ValidSSHKeyName(given[0]); err != nil {
		return "", sandbox.SSHLogin{}, err
	}
	login, err := sandbox.ParseSSHServer(given[1])

	return given[0], login, err
}

func (a App) askHostKey(ctx context.Context, key client.SSHKey, login sandbox.SSHLogin, scanned client.SSHHostKey) error {
	var lines []string
	if len(key.Sandboxes) != 0 {
		lines = append(lines, "These sandboxes hold "+key.Name+" and will be able to log in: "+strings.Join(key.Sandboxes, ", "))
	}
	algorithm, _, _ := strings.Cut(scanned.HostKey, " ")
	lines = append(lines, login.Host+" says it is "+scanned.Fingerprint+" ("+algorithm+").", "Is this the right server?")

	confirm := a.confirm
	if confirm == nil {
		confirm = term.New(a.stdin(), a.Out, os.Getenv).Confirm
	}
	yes, err := confirm(ctx, strings.Join(lines, "\n"), false)
	if errors.Is(err, term.ErrNotTerminal) {
		return fmt.Errorf("ssh-key allow asks whether %s is the right server and there is no terminal to ask on: pass --host-key with the key or fingerprint you expect", login.Host)
	}
	if err != nil {
		return err
	}
	if !yes {
		return errors.New("ssh-key allow cancelled; nothing changed")
	}

	return nil
}

func (a App) sshKeyDisallow(ctx context.Context, args []string) error {
	name, login, err := parseSSHServer("disallow", newFlags("ssh-key disallow"), args)
	if err != nil {
		return err
	}
	c, err := a.client()
	if err != nil {
		return err
	}
	if _, err := c.DisallowSSHServer(ctx, name, login); err != nil {
		return err
	}

	return a.print(serverText(login.User, login.Host, login.Port))
}

func serverText(user, host string, port int) string { return fmt.Sprintf("%s@%s:%d", user, host, port) }

func (a App) sshKeyList(ctx context.Context, args []string) error {
	flags := newFlags("ssh-key list")
	format := addFormatFlag(flags, formatTable)
	if err := parseVerb(flags, args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("ssh-key list takes no arguments, got %s", gotArgs(flags.Args()))
	}
	c, err := a.client()
	if err != nil {
		return err
	}
	result, err := c.ListSSHKeys(ctx)
	if err != nil {
		return err
	}
	if err := writeSSHKeys(a.Out, *format, result.SSHKeys); err != nil {
		return err
	}
	// The readable keys are listed before the error, so one broken file does not hide the rest.
	if len(result.Warnings) != 0 {
		return errors.New(strings.Join(result.Warnings, "; "))
	}

	return nil
}

func writeSSHKeys(w io.Writer, format outputFormat, keys []client.SSHKey) error {
	if format == formatJSON {
		return writeJSON(w, nonNil(keys))
	}

	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	fmt.Fprintln(tw, "NAME\tSERVERS\tSANDBOXES\tFINGERPRINT\tUPDATED")
	for _, key := range keys {
		fmt.Fprintf(tw, "%s\t%d\t%d\t%s\t%s\n", key.Name, len(key.Servers), len(key.Sandboxes), key.Fingerprint, humanAge(key.UpdatedAt))
	}
	if err := tw.Flush(); err != nil {
		return fmt.Errorf("write the output: %w", err)
	}

	return nil
}

func (a App) sshKeyShow(ctx context.Context, args []string) error {
	flags := newFlags("ssh-key show")
	format := addFormatFlag(flags, formatTable)
	if err := parseVerb(flags, args); err != nil {
		return err
	}
	if flags.NArg() != 1 {
		return fmt.Errorf("ssh-key show takes one name, got %s", gotArgs(flags.Args()))
	}
	c, err := a.client()
	if err != nil {
		return err
	}
	key, err := c.SSHKey(ctx, flags.Arg(0))
	if err != nil {
		return err
	}
	if *format == formatJSON {
		return writeJSON(a.Out, key)
	}

	return writeSSHKey(a.Out, key)
}

func writeSSHKey(w io.Writer, key client.SSHKey) error {
	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	fmt.Fprintf(tw, "Name:\t%s\n", key.Name)
	fmt.Fprintf(tw, "Public key:\t%s\n", key.PublicKey)
	fmt.Fprintf(tw, "Fingerprint:\t%s\n", key.Fingerprint)
	fmt.Fprintf(tw, "Updated:\t%s\n", humanAge(key.UpdatedAt))
	for i, name := range key.Sandboxes {
		fmt.Fprintf(tw, "%s\t%s\n", heading(i, "Sandboxes:"), name)
	}
	for i, server := range key.Servers {
		fmt.Fprintf(tw, "%s\t%s\n", heading(i, "Servers:"), serverText(server.User, server.Host, server.Port))
	}
	if err := tw.Flush(); err != nil {
		return fmt.Errorf("write the output: %w", err)
	}

	return nil
}

// heading names the first line of a list and leaves the rest under it.
func heading(i int, text string) string {
	if i == 0 {
		return text
	}

	return ""
}

func (a App) sshKeyRemove(ctx context.Context, args []string) error {
	name, force, err := parseForcedSSHKeyName("remove", args)
	if err != nil {
		return err
	}
	c, err := a.client()
	if err != nil {
		return err
	}
	if err := c.RemoveSSHKey(ctx, name, force); err != nil {
		return err
	}

	return a.print(name)
}

func (a App) sshKeyGrant(ctx context.Context, args []string) error {
	return a.changeSSHGrant(ctx, "grant", args, (*client.Client).GrantSSHKey)
}

func (a App) sshKeyUngrant(ctx context.Context, args []string) error {
	return a.changeSSHGrant(ctx, "ungrant", args, (*client.Client).UngrantSSHKey)
}

func (a App) changeSSHGrant(ctx context.Context, verb string, args []string, change func(*client.Client, context.Context, string, string) (client.Sandbox, error)) error {
	flags := newFlags("ssh-key " + verb)
	if err := parseVerb(flags, args); err != nil {
		return err
	}
	if flags.NArg() != 2 {
		return fmt.Errorf("ssh-key %s takes a sandbox and a key name, got %s", verb, gotArgs(flags.Args()))
	}
	c, err := a.client()
	if err != nil {
		return err
	}
	sb, err := change(c, ctx, flags.Arg(0), flags.Arg(1))
	if err != nil {
		return err
	}

	return a.print(sb.ID)
}
