package serve

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sync"
	"time"
)

const (
	// logCap is the size past which serve moves its log aside itself, between two newsyslog runs.
	logCap = 64 << 20
	// logOverflow is the suffix of the one file a capped log moves to; newsyslog's own archives end in .0 to .6.
	logOverflow = ".overflow"
	// logCheckInterval bounds how long serve writes to a file newsyslog moved away, or past the cap.
	logCheckInterval = time.Second
)

// logFile is a log serve reopens on its own: launchd holds the file it opened for good, and serve has no pid file for newsyslog to signal.
type logFile struct {
	path     string
	limit    int64
	interval time.Duration

	mu      sync.Mutex
	f       *os.File
	checked time.Time
}

func openLogFile(path string) (*logFile, error) {
	l := &logFile{path: path, limit: logCap, interval: logCheckInterval}
	if err := l.reopen(); err != nil {
		return nil, err
	}

	return l, nil
}

// Write checks the path at most once an interval, so a rotation costs no stat per line.
func (l *logFile) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	var rotateErr error
	if time.Since(l.checked) >= l.interval {
		l.checked = time.Now()
		rotateErr = l.rotate()
	}
	n, err := l.f.Write(p)
	if err != nil {
		err = fmt.Errorf("write the log %s: %w", l.path, err)
	}

	return n, errors.Join(rotateErr, err)
}

// rotate reopens the path once newsyslog moved the open file away, and first moves the file to its overflow once it passed the cap.
func (l *logFile) rotate() error {
	open, err := l.f.Stat()
	if err != nil {
		return fmt.Errorf("measure the log %s: %w", l.path, err)
	}
	current, err := os.Stat(l.path)
	if errors.Is(err, fs.ErrNotExist) {
		return l.reopen()
	}
	if err != nil {
		return fmt.Errorf("measure the log %s: %w", l.path, err)
	}
	if !os.SameFile(open, current) {
		return l.reopen()
	}
	if current.Size() < l.limit {
		return nil
	}
	if err := os.Rename(l.path, l.path+logOverflow); err != nil {
		return fmt.Errorf("move the log %s aside past its cap of %d bytes: %w", l.path, l.limit, err)
	}

	return l.reopen()
}

func (l *logFile) reopen() error {
	f, err := os.OpenFile(l.path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return fmt.Errorf("open the log %s: %w", l.path, err)
	}
	old := l.f
	l.f = f
	if old == nil {
		return nil
	}
	if err := old.Close(); err != nil {
		return fmt.Errorf("close the rotated log %s: %w", l.path, err)
	}

	return nil
}

func (l *logFile) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.f.Close(); err != nil {
		return fmt.Errorf("close the log %s: %w", l.path, err)
	}

	return nil
}
