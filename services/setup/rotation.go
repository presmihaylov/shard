package setup

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// oldNewsyslogTemplate is the line every release before the N flag wrote: root's newsyslog signalled the pid in a file the daemon's user can write.
const oldNewsyslogTemplate = `# logfilename                [owner:group]   mode count size(KB) when flags pid_file                   sig_num
# macOS newsyslog keeps .0 to .count, so a count of 6 keeps seven old files.
/var/log/shard/daemon.log    __USER__:staff  600  6     10240    *    -     /var/lib/shard/daemon.pid  1
`

// rotationChange says whether an upgrade rewrites the Mac's newsyslog file, and whether it keeps a copy first: one setup never wrote may hold an admin's own lines.
type rotationChange struct {
	rewrite bool
	backup  bool
}

// planRotation compares the newsyslog file setup owns with the current one; a missing file or one the manifest does not own is left alone.
func planRotation(h Host, m Manifest) (rotationChange, error) {
	if h.OS != "darwin" || !slices.ContainsFunc(m.Files, func(o Owned) bool { return o.Path == newsyslog }) {
		return rotationChange{}, nil
	}
	held, err := os.ReadFile(rooted(h, newsyslog))
	if errors.Is(err, fs.ErrNotExist) {
		return rotationChange{}, nil
	}
	if err != nil {
		return rotationChange{}, fmt.Errorf("read %s: %w", newsyslog, err)
	}
	user := daemonUser(h)
	if string(held) == newsyslogText(user) {
		return rotationChange{}, nil
	}

	return rotationChange{rewrite: true, backup: string(held) != strings.ReplaceAll(oldNewsyslogTemplate, "__USER__", user)}, nil
}

// rotationBackup is where a changed newsyslog file goes; newsyslog reads only *.conf in its directory, so the copy is never parsed.
func rotationBackup(now time.Time) string {
	return newsyslog + ".bak-" + now.UTC().Format("20060102T150405Z")
}

// rewriteRotation copies a changed file aside, then installs the current newsyslog file the way setup first did.
func rewriteRotation(ctx context.Context, h Host, c rotationChange, backup string) (err error) {
	if c.backup {
		if _, err := privileged(ctx, h, "install", "-o", "0", "-g", "0", "-m", "0644", rooted(h, newsyslog), rooted(h, backup)); err != nil {
			return fmt.Errorf("keep a copy of %s at %s: %w", newsyslog, backup, err)
		}
	}
	dir, err := os.MkdirTemp("", "shard-rotation-*")
	if err != nil {
		return fmt.Errorf("create a staging directory: %w", err)
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	staged := filepath.Join(dir, "shard.conf")
	if err := os.WriteFile(staged, []byte(newsyslogText(daemonUser(h))), 0o600); err != nil {
		return err
	}

	return installFile(ctx, h, staged, newsyslog, "0644")
}
