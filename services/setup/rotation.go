package setup

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// oldNewsyslogTemplate is the line every release before the N flag wrote: root's newsyslog signalled the pid in a file the daemon's user can write.
const oldNewsyslogTemplate = `# logfilename                [owner:group]   mode count size(KB) when flags pid_file                   sig_num
# macOS newsyslog keeps .0 to .count, so a count of 6 keeps seven old files.
/var/log/shard/daemon.log    __USER__:staff  600  6     10240    *    -     /var/lib/shard/daemon.pid  1
`

// rotationChange is what setup does to the Mac's newsyslog file. Every path that writes the file (install, repair, the service step a repair reruns, upgrade) plans it with macRotation and writes it with rewriteRotation, so each uses the installed account and copies an edited file aside first.
type rotationChange struct {
	rewrite bool
	// absent is a first install: no file is there yet.
	absent bool
	// backup is where a file setup did not write is copied first; "" when the file is setup's.
	backup string
	// user is the installed account: the one the daemon runs as, so the new line gives the log to the process that reopens it.
	user string
	// held is the file as the plan read it; the rewrite stops if it changed since.
	held string
}

// problem names what is wrong with the file for repair's list.
func (c rotationChange) problem() string {
	if c.backup != "" {
		return newsyslog + " is not the current log rotation file."
	}

	return newsyslog + " has the old rule, where root signals a process named in a file under " + DataDir + "."
}

// ownedBy keeps the change only for a file m records and that is there, since upgrade and repair report and replace only what setup installed.
func (c rotationChange) ownedBy(h Host, m Manifest) rotationChange {
	if h.OS != "darwin" || c.absent || !slices.ContainsFunc(m.Files, func(o Owned) bool { return o.Path == newsyslog }) {
		return rotationChange{}
	}

	return c
}

// ownedRotation is the change upgrade makes: none off a Mac, where no plan reads the plist.
func ownedRotation(h Host, m Manifest) (rotationChange, error) {
	if h.OS != "darwin" {
		return rotationChange{}, nil
	}
	c, err := macRotation(h)

	return c.ownedBy(h, m), err
}

// macRotation plans the newsyslog file for the installed account.
func macRotation(h Host) (rotationChange, error) {
	account, err := macAccount(h)
	if err != nil {
		return rotationChange{}, err
	}

	return planRotation(h, account, time.Now())
}

func planRotation(h Host, account string, now time.Time) (rotationChange, error) {
	held, err := os.ReadFile(rooted(h, newsyslog))
	if errors.Is(err, fs.ErrNotExist) {
		return rotationChange{rewrite: true, absent: true, user: account}, nil
	}
	if err != nil {
		return rotationChange{}, fmt.Errorf("read %s: %w", newsyslog, err)
	}
	c := rotationChange{user: account, held: string(held)}
	if c.held == newsyslogText(account) {
		return c, nil
	}
	c.rewrite = true
	if c.held != strings.ReplaceAll(oldNewsyslogTemplate, "__USER__", account) {
		c.backup = rotationBackup(now)
	}

	return c, nil
}

// macAccount is the account an installed daemon runs as, which may not be the admin running setup now: the launchd plist's UserName, else the owner of the data directory, else the person setup runs for, as on a first install.
func macAccount(h Host) (string, error) {
	if account, err := serviceUser(h); err != nil || account != "" {
		return account, err
	}
	info, err := os.Stat(rooted(h, DataDir))
	if errors.Is(err, fs.ErrNotExist) {
		return daemonUser(h), nil
	}
	if err != nil {
		return "", fmt.Errorf("check %s: %w", DataDir, err)
	}
	uid := owner(info)
	if person, err := personUID(h); (err == nil && person == uid) || uid <= 0 {
		return daemonUser(h), nil
	}
	u, err := user.LookupId(strconv.Itoa(uid))
	if err != nil {
		return "", fmt.Errorf("find the user who owns %s: %w", DataDir, err)
	}

	return u.Username, nil
}

// serviceUser is the UserName of the installed launchd plist; "" when there is no plist or it names no one.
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
	account, _, _ := strings.Cut(rest, "</string>")

	return account, nil
}

// rotationBackup is where a changed newsyslog file goes; newsyslog reads only *.conf in its directory, so the copy is never parsed.
func rotationBackup(now time.Time) string {
	return newsyslog + ".bak-" + now.UTC().Format("20060102T150405Z")
}

// rewriteRotation checks the file is still what the plan read, copies an edited one aside, then installs the current newsyslog file; a retry that finds it current does nothing.
func rewriteRotation(ctx context.Context, h Host, c rotationChange) (err error) {
	if !c.rewrite {
		return nil
	}
	now, err := os.ReadFile(rooted(h, newsyslog))
	gone := errors.Is(err, fs.ErrNotExist)
	if err != nil && !gone {
		return fmt.Errorf("read %s: %w", newsyslog, err)
	}
	if string(now) == newsyslogText(c.user) {
		return nil
	}
	if gone != c.absent || string(now) != c.held {
		return &Problem{Lines: []string{newsyslog + " changed after setup read it, so setup left it as it is.", "Run shard setup again to review it."}}
	}
	if c.backup != "" {
		if _, err := privileged(ctx, h, "install", "-o", "0", "-g", "0", "-m", "0644", rooted(h, newsyslog), rooted(h, c.backup)); err != nil {
			return fmt.Errorf("keep a copy of %s at %s: %w", newsyslog, c.backup, err)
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
func rotationReview(c rotationChange) []string {
	if c.backup == "" {
		return nil
	}

	return []string{"    " + newsyslog + " holds lines setup did not write, so setup keeps a copy at " + c.backup + "."}
}
