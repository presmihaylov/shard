package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/presmihaylov/shard/services/sandbox"
)

// rebuild moves a sandbox to another image, says what did not move with it, and prints its id.
func (a App) rebuild(ctx context.Context, args []string) error {
	ref, req, err := parseRebuild(args)
	if err != nil {
		return err
	}

	c, err := a.client()
	if err != nil {
		return err
	}

	sb, err := c.RebuildSandbox(ctx, ref, req)
	if err != nil {
		return err
	}
	a.note(rebuiltNote(sb.Image, req.Keep))

	return a.print(sb.ID)
}

func rebuiltNote(image string, keep []string) string {
	if len(keep) == 0 {
		return fmt.Sprintf("runs on %s; every change to the old filesystem was deleted, installed packages included", image)
	}

	return fmt.Sprintf("runs on %s; kept the changes under %s, and deleted every other change to the old filesystem, installed packages included", image, strings.Join(keep, ", "))
}

func parseRebuild(args []string) (string, sandbox.RebuildRequest, error) {
	var req sandbox.RebuildRequest

	flags := newFlags("rebuild")
	flags.StringVar(&req.Image, "image", "", "")
	flags.Func("keep", "", func(path string) error {
		req.Keep = append(req.Keep, path)

		return nil
	})

	if err := parseVerb(flags, args); err != nil {
		return "", sandbox.RebuildRequest{}, err
	}
	if flags.NArg() != 1 {
		return "", sandbox.RebuildRequest{}, fmt.Errorf("rebuild takes one sandbox id or name, got %s", gotArgs(flags.Args()))
	}
	if req.Image == "" {
		return "", sandbox.RebuildRequest{}, errors.New("rebuild needs --image, the image the sandbox moves to")
	}

	return flags.Arg(0), req, nil
}
