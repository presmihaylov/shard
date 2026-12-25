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
	// macServeLog is where launchd writes serve's output on a Mac, as services/setup lays it out; nothing rotates it.
	macServeLog = "/var/log/shard/serve.log"
	// logCap is the size past which serve empties macServeLog.
	logCap = 64 << 20
	// logCapEvery is how often serve looks at the size of its log file.
	logCapEvery = time.Minute
)

// capLog empties out each time it passes limit, while ctx lasts. It acts only when out is the file at managed, so a
// log an operator pointed serve at with >> keeps its history, and only when that file was opened for append, as launchd
// opens StandardOutPath, so every later write lands at the new end and the file never gains a hole.
func capLog(ctx context.Context, out io.Writer, managed string, limit int64, every time.Duration, logger *log.Logger) {
	f, ok := out.(*os.File)
	if !ok || !sameFile(f, managed) || !appendFile(f) {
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

// sameFile reports whether f is the file at name.
func sameFile(f *os.File, name string) bool {
	open, err := f.Stat()
	if err != nil {
		return false
	}
	at, err := os.Stat(name)

	return err == nil && os.SameFile(open, at)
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
