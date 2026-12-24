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

// rotationChange says whether setup rewrites the Mac's newsyslog file, for which account, and whether it keeps a copy first: one setup never wrote may hold an admin's own lines.
type rotationChange struct {
	rewrite bool
	backup  bool
	// user is the account the installed launchd service runs the daemon as, so the new line gives the log to the process that reopens it.
	user string
	// held is the file as the review showed it; the rewrite stops if it changed since.
	held string
}

// problem names what is wrong with the file for repair's list.
func (c rotationChange) problem() string {
	if c.backup {
		return newsyslog + " is not the current log rotation file."
	}

	return newsyslog + " has the old rule, where root signals a process named in a file under " + DataDir + "."
}

// planRotation compares the newsyslog file setup owns with the current one; a missing file, one the manifest does not own, or a service that names no account is left alone.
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
	user, err := serviceUser(h)
	if err != nil || user == "" {
		return rotationChange{}, err
	}
	if string(held) == newsyslogText(user) {
		return rotationChange{}, nil
	}

	return rotationChange{
		rewrite: true,
		backup:  string(held) != strings.ReplaceAll(oldNewsyslogTemplate, "__USER__", user),
		user:    user,
		held:    string(held),
	}, nil
}

// serviceUser is the UserName of the installed launchd plist, which may not be the admin running setup now; "" when there is no plist or it names no one.
func serviceUser(h Host) (string, error) {
	body, err := os.ReadFile(rooted(h, launchdPlist))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read %s: %w", launchdPlist, err)
	}
	_, rest, ok := strings.Cut(strings.Join(strings.Fields(string(body)), ""), "<key>UserName</key><string>")
	if !ok {
		return "", nil
	}
	user, _, _ := strings.Cut(rest, "</string>")

	return user, nil
}

// rotationBackup is where a changed newsyslog file goes; newsyslog reads only *.conf in its directory, so the copy is never parsed.
func rotationBackup(now time.Time) string {
	return newsyslog + ".bak-" + now.UTC().Format("20060102T150405Z")
}

// rewriteRotation checks the file is still what the review showed, copies a changed one aside, then installs the current newsyslog file the way setup first did.
func rewriteRotation(ctx context.Context, h Host, c rotationChange, backup string) (err error) {
	now, err := os.ReadFile(rooted(h, newsyslog))
	if err != nil {
		return fmt.Errorf("read %s: %w", newsyslog, err)
	}
	if string(now) != c.held {
		return &Problem{Lines: []string{newsyslog + " changed after setup showed what it would do, so setup left it as it is.", "Run shard setup again to review it."}}
	}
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
	if err := os.WriteFile(staged, []byte(newsyslogText(c.user)), 0o600); err != nil {
		return err
	}

	return installFile(ctx, h, staged, newsyslog, "0644")
}

// rotationReview is the review's line for a copy setup keeps, or nothing.
func rotationReview(c rotationChange, backup string) []string {
	if !c.backup {
		return nil
	}

	return []string{"    It holds lines setup did not write. Setup keeps a copy at " + backup + "."}
}
