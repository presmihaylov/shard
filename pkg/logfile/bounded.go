package logfile

import (
	"errors"
	"fmt"
	"io"
	"os"
)

// Bounded is a log this process alone appends to: before a write would take it past max, the log becomes Rotated and a new one starts, so the two never hold more than twice max.
type Bounded struct {
	path string
	max  int64
	// file is nil after a rotation whose open failed, and the next write opens the log again.
	file *os.File
}

// OpenBounded opens the log at path for appends, as a log of at most max bytes.
func OpenBounded(path string, max int64) (*Bounded, error) {
	file, err := openBound(path, max)
	if err != nil {
		return nil, err
	}

	return &Bounded{path: path, max: max, file: file}, nil
}

// openBound cuts a log an older, unbounded writer left past max to its tail, then opens it for appends.
func openBound(path string, max int64) (*os.File, error) {
	if max < 1 {
		return nil, fmt.Errorf("a log bound of %d bytes holds nothing", max)
	}
	if err := Truncate(path, max); err != nil {
		return nil, err
	}

	return openAppend(path)
}

// Write keeps only the newest max bytes of a write longer than the bound, which is all the log could hold of it.
func (b *Bounded) Write(p []byte) (int, error) {
	n := len(p)
	if int64(len(p)) > b.max {
		p = p[int64(len(p))-b.max:]
	}
	if err := b.room(int64(len(p))); err != nil {
		return 0, err
	}
	if _, err := b.file.Write(p); err != nil {
		return 0, fmt.Errorf("write %s: %w", b.path, err)
	}

	return n, nil
}

// room rotates the log when n more bytes would take it past max.
func (b *Bounded) room(n int64) error {
	if b.file == nil {
		file, err := openAppend(b.path)
		if err != nil {
			return err
		}
		b.file = file
	}
	info, err := b.file.Stat()
	if err != nil {
		return fmt.Errorf("measure %s: %w", b.path, err)
	}
	if info.Size()+n <= b.max {
		return nil
	}

	if err := os.Rename(b.path, Rotated(b.path)); err != nil {
		return fmt.Errorf("rotate %s: %w", b.path, err)
	}
	rotated := b.file
	b.file = nil
	if err := rotated.Close(); err != nil {
		return fmt.Errorf("close the rotated %s: %w", b.path, err)
	}
	file, err := openAppend(b.path)
	if err != nil {
		return err
	}
	b.file = file

	return nil
}

// Close closes the log the writer holds now, which a rotation may have replaced.
func (b *Bounded) Close() error {
	if b.file == nil {
		return nil
	}

	return b.file.Close()
}

// openAppend opens the log at path for appends, made if it is not there yet.
func openAppend(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}

	return f, nil
}

// Copy drains r into w until r ends, and reads on past a failed write so whoever writes r never blocks on a full pipe; it answers the first failure.
func Copy(w io.Writer, r io.Reader) error {
	buf := make([]byte, 64<<10)
	var failed error
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil && failed == nil {
				failed = werr
			}
		}
		if errors.Is(err, io.EOF) {
			return failed
		}
		if err != nil {
			return errors.Join(failed, fmt.Errorf("read the log's input: %w", err))
		}
	}
}

// Tail reads at most the last n bytes of the log at path from its end, so a log of any size costs one short read.
func Tail(path string, n int64) (_ []byte, err error) {
	f, err := Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()

	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", path, err)
	}
	from := max(info.Size()-n, 0)
	buf := make([]byte, info.Size()-from)
	read, err := f.ReadAt(buf, from)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("read the tail of %s: %w", path, err)
	}

	return buf[:read], nil
}
