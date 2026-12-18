package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/sandbox"
)

// stopOptions is one parsed shard stop invocation.
type stopOptions struct {
	ids []string
	req sandbox.StopRequest
}

// stop asks the daemon to end each sandbox and prints the id it acted on, which is never the name typed.
func (a App) stop(ctx context.Context, args []string) error {
	opts, err := parseStop(args)
	if err != nil {
		return err
	}

	c, err := a.client()
	if err != nil {
		return err
	}

	return a.each(ctx, opts.ids, func(ref string) error {
		sb, err := c.StopSandbox(ctx, ref, opts.req)
		if err != nil {
			return err
		}

		return a.print(sb.ID)
	})
}

func parseStop(args []string) (stopOptions, error) {
	var opts stopOptions

	flags := newFlags("stop")
	flags.Var(graceFlag{&opts.req.GraceSeconds}, "grace", "")

	if err := parseVerb(flags, args); err != nil {
		return stopOptions{}, err
	}

	ids, err := sandboxRefs("stop", flags.Args())
	if err != nil {
		return stopOptions{}, err
	}
	opts.ids = ids

	return opts, nil
}

// graceFlag is a grace in whole seconds from 0 to 15 minutes, nil until the flag is given.
type graceFlag struct{ seconds **int }

var _ flag.Value = graceFlag{}

func (g graceFlag) String() string {
	if g.seconds == nil || *g.seconds == nil {
		return ""
	}

	return (time.Duration(**g.seconds) * time.Second).String()
}

func (g graceFlag) Set(value string) error {
	d, err := time.ParseDuration(value)
	if err != nil {
		return errors.New("want a duration such as 2m")
	}
	if d < 0 || d > models.MaxStopGrace {
		return fmt.Errorf("want 0s to %s", short(models.MaxStopGrace))
	}
	if d%time.Second != 0 {
		return errors.New("want whole seconds")
	}
	*g.seconds = new(int(d / time.Second))

	return nil
}
