package serve

import (
	"context"
	"io"
	"log"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

const (
	// logCap is the size past which serve empties the log file it writes to, since nothing rotates serve.log on a Mac.
	logCap = 64 << 20
	// logCapEvery is how often serve looks at the size of its log file.
	logCapEvery = time.Minute
)

// capLog empties out each time it passes limit, while ctx lasts. It acts only on a regular file opened for append, as
// launchd opens StandardOutPath, so every later write lands at the new end and the file never gains a hole.
func capLog(ctx context.Context, out io.Writer, limit int64, every time.Duration, logger *log.Logger) {
	f, ok := out.(*os.File)
	if !ok || !appendFile(f) {
		return
	}

	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		st, err := f.Stat()
		if err != nil {
			logger.Printf("serve: stop capping the log: %v", err)

			return
		}
		if st.Size() <= limit {
			continue
		}
		if err := f.Truncate(0); err != nil {
			logger.Printf("serve: stop capping the log: empty %s: %v", f.Name(), err)

			return
		}
		logger.Printf("serve: emptied the log, which passed %d bytes", limit)
	}
}

// appendFile reports whether f is a regular file every write appends to.
func appendFile(f *os.File) bool {
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return false
	}

	flags, err := unix.FcntlInt(f.Fd(), unix.F_GETFL, 0)

	return err == nil && flags&unix.O_APPEND != 0
}
