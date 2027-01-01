package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/pty"
	"github.com/presmihaylov/shard/services/client"
	"github.com/presmihaylov/shard/services/sandbox"
)

// vpnSet reads the config or the auth key from stdin only: an argument would show it in the process list.
func (a App) vpnSet(ctx context.Context, args []string) error {
	flags := newFlags("vpn set")
	kind := flags.String("type", "", "")
	host := flags.String("hostname", "", "")
	if err := parseVerb(flags, args); err != nil {
		return err
	}
	if flags.NArg() != 1 || slices.ContainsFunc(flags.Args(), func(s string) bool { return strings.HasPrefix(s, "-") }) {
		return errors.New("vpn set takes its flags and then one name: shard vpn set --type wireguard|tailscale NAME")
	}
	name := flags.Arg(0)
	if err := sandbox.ValidVPNName(name); err != nil {
		return err
	}
	req := sandbox.VPNRequest{Type: models.VPNType(*kind), Hostname: *host}
	what := ""
	switch req.Type {
	case models.VPNWireGuard:
		what = "WireGuard config"
	case models.VPNTailscale:
		what = "Tailscale auth key"
	default:
		return errors.New("vpn set needs --type wireguard or --type tailscale")
	}
	c, err := a.client()
	if err != nil {
		return err
	}
	if pty.IsTerminal(a.stdin()) {
		return fmt.Errorf("vpn set reads the %s from input: shard vpn set --type %s %s < FILE", what, req.Type, name)
	}
	secret, err := readVPNSecret(pty.Input(ctx, a.stdin()), what)
	if err != nil {
		return err
	}
	if req.Type == models.VPNWireGuard {
		req.Config = secret
	}
	if req.Type == models.VPNTailscale {
		req.AuthKey = strings.TrimSpace(secret)
	}
	v, err := c.SetVPN(ctx, name, req)
	if err != nil {
		return err
	}

	return a.print(v.Name)
}

func (a App) vpnOwner(ctx context.Context, args []string) error {
	flags := newFlags("vpn owner")
	remove := flags.Bool("clear", false, "")
	if err := parseVerb(flags, args); err != nil {
		return err
	}
	want := 2
	if *remove {
		want = 1
	}
	if flags.NArg() != want || !*remove && flags.Arg(1) == "" {
		return errors.New("vpn owner takes a vpn name and an owner, or --clear and a vpn name")
	}
	c, err := a.client()
	if err != nil {
		return err
	}
	v, err := c.SetVPNOwner(ctx, flags.Arg(0), flags.Arg(1))
	if err != nil {
		return err
	}

	return a.print(v.Name)
}

func readVPNSecret(in io.Reader, what string) (string, error) {
	blob, err := io.ReadAll(io.LimitReader(in, maxSecretBytes+1))
	if err != nil {
		return "", fmt.Errorf("read the %s from input: %w", what, err)
	}
	if len(blob) > maxSecretBytes {
		return "", fmt.Errorf("the input is longer than %d bytes, and no %s is", maxSecretBytes, what)
	}
	if strings.TrimSpace(string(blob)) == "" {
		return "", fmt.Errorf("the input is empty: give the %s on it", what)
	}

	return string(blob), nil
}

func (a App) vpnList(ctx context.Context, args []string) error {
	flags := newFlags("vpn list")
	format := addFormatFlag(flags, formatTable)
	if err := parseVerb(flags, args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("vpn list takes no arguments, got %s", gotArgs(flags.Args()))
	}
	c, err := a.client()
	if err != nil {
		return err
	}
	result, err := c.ListVPNs(ctx)
	if err != nil {
		return err
	}
	if err := writeVPNs(a.Out, *format, result.VPNs); err != nil {
		return err
	}
	// The readable VPNs are listed before the error, so one broken file does not hide the rest.
	if len(result.Warnings) != 0 {
		return errors.New(strings.Join(result.Warnings, "; "))
	}

	return nil
}

func writeVPNs(w io.Writer, format outputFormat, vpns []client.VPN) error {
	if format == formatJSON {
		return writeJSON(w, nonNil(vpns))
	}

	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	fmt.Fprintln(tw, "NAME\tTYPE\tSTATUS\tROUTES\tSANDBOXES\tUPDATED")
	for _, v := range vpns {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%d\t%s\n", v.Name, v.Type, v.Status, len(v.Routes), len(v.Sandboxes), humanAge(v.UpdatedAt))
	}
	if err := tw.Flush(); err != nil {
		return fmt.Errorf("write the output: %w", err)
	}

	return nil
}

func (a App) vpnShow(ctx context.Context, args []string) error {
	flags := newFlags("vpn show")
	format := addFormatFlag(flags, formatTable)
	if err := parseVerb(flags, args); err != nil {
		return err
	}
	if flags.NArg() != 1 {
		return fmt.Errorf("vpn show takes one name, got %s", gotArgs(flags.Args()))
	}
	c, err := a.client()
	if err != nil {
		return err
	}
	v, err := c.VPN(ctx, flags.Arg(0))
	if err != nil {
		return err
	}
	if *format == formatJSON {
		return writeJSON(a.Out, v)
	}

	return writeVPN(a.Out, v)
}

func writeVPN(w io.Writer, v client.VPN) error {
	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	fmt.Fprintf(tw, "Name:\t%s\n", v.Name)
	fmt.Fprintf(tw, "Type:\t%s\n", v.Type)
	if v.Owner != "" {
		fmt.Fprintf(tw, "Owner:\t%s\n", v.Owner)
	}
	fmt.Fprintf(tw, "Status:\t%s\n", v.Status)
	if v.Reason != "" {
		fmt.Fprintf(tw, "Reason:\t%s\n", v.Reason)
	}
	if v.Identity.DeviceName != "" {
		fmt.Fprintf(tw, "Device:\t%s\n", v.Identity.DeviceName)
	}
	for i, tag := range v.Identity.Tags {
		fmt.Fprintf(tw, "%s\t%s\n", heading(i, "Tags:"), tag)
	}
	for i, addr := range v.Identity.Addresses {
		fmt.Fprintf(tw, "%s\t%s\n", heading(i, "Addresses:"), addr)
	}
	fmt.Fprintf(tw, "Updated:\t%s\n", humanAge(v.UpdatedAt))
	for i, route := range v.Routes {
		fmt.Fprintf(tw, "%s\t%s\n", heading(i, "Routes:"), route)
	}
	for i, domain := range v.Domains {
		fmt.Fprintf(tw, "%s\t%s\n", heading(i, "Domains:"), domain)
	}
	for i, name := range v.Sandboxes {
		fmt.Fprintf(tw, "%s\t%s\n", heading(i, "Sandboxes:"), name)
	}
	if err := tw.Flush(); err != nil {
		return fmt.Errorf("write the output: %w", err)
	}

	return nil
}

func (a App) vpnRemove(ctx context.Context, args []string) error {
	flags := newFlags("vpn remove")
	force := flags.Bool("force", false, "")
	if err := parseVerb(flags, args); err != nil {
		return err
	}
	if flags.NArg() != 1 {
		return fmt.Errorf("vpn remove takes one name, got %s", gotArgs(flags.Args()))
	}
	if err := sandbox.ValidVPNName(flags.Arg(0)); err != nil {
		return err
	}
	c, err := a.client()
	if err != nil {
		return err
	}
	if err := c.RemoveVPN(ctx, flags.Arg(0), *force); err != nil {
		return err
	}

	return a.print(flags.Arg(0))
}

func (a App) vpnGrant(ctx context.Context, args []string) error {
	return a.changeVPNGrant(ctx, "grant", args, (*client.Client).GrantVPN)
}

func (a App) vpnUngrant(ctx context.Context, args []string) error {
	return a.changeVPNGrant(ctx, "ungrant", args, (*client.Client).UngrantVPN)
}

func (a App) changeVPNGrant(ctx context.Context, verb string, args []string, change func(*client.Client, context.Context, string, string) (client.Sandbox, error)) error {
	flags := newFlags("vpn " + verb)
	if err := parseVerb(flags, args); err != nil {
		return err
	}
	if flags.NArg() != 2 {
		return fmt.Errorf("vpn %s takes a sandbox and a vpn name, got %s", verb, gotArgs(flags.Args()))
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
