package daemon

import (
	"bytes"
	"errors"
	"log"
	"testing"
)

// A process name or a guest's error that carries a newline or an escape stays inside the one entry that quotes it.
func TestALogEntryStaysOneLine(t *testing.T) {
	var out bytes.Buffer
	logger := log.New(oneLine{out: &out}, "", 0)

	logger.Printf("api: logs of process %s: %v", "web\n2026/12/24 10:00:00 sandbox sb-1 removed", errors.New("refused \x1b]52;c;cHduZWQ=\a\x1b[2J"))
	logger.Printf("api: second\tentry")

	want := "api: logs of process web\\n2026/12/24 10:00:00 sandbox sb-1 removed: refused \\x1b]52;c;cHduZWQ=\\a\\x1b[2J\n" +
		"api: second\tentry\n"
	if got := out.String(); got != want {
		t.Errorf("the log holds %q, want %q", got, want)
	}
}
