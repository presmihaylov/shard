package daemon

import (
	"fmt"
	"io"
	"strings"

	"github.com/presmihaylov/shard/pkg/term"
)

// oneLine keeps each write to the daemon's log one line, so a guest's or a caller's words inside a message cannot forge another entry or drive the terminal that shows it.
type oneLine struct{ out io.Writer }

func (o oneLine) Write(p []byte) (int, error) {
	text, ended := strings.CutSuffix(string(p), "\n")
	line := term.EscapeLine(text)
	if ended {
		line += "\n"
	}
	if _, err := io.WriteString(o.out, line); err != nil {
		return 0, fmt.Errorf("write the daemon log: %w", err)
	}

	return len(p), nil
}
