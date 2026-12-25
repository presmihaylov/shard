package term

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Escape writes each control character of s as its Go escape, tab and newline aside, so text from a server or a guest cannot drive the terminal.
func Escape(s string) string { return escapeControls(s, "\t\n") }

// EscapeLine is Escape with the newline escaped too, so the text stays one line of a log.
func EscapeLine(s string) string { return escapeControls(s, "\t") }

func escapeControls(s, keep string) string {
	var b strings.Builder
	for len(s) > 0 {
		r, size := utf8.DecodeRuneInString(s)
		switch {
		case r == utf8.RuneError && size == 1:
			// A stray byte such as 0x9b is a C1 control to a terminal that reads 8-bit codes.
			fmt.Fprintf(&b, `\x%02x`, s[0])
		case unicode.IsControl(r) && !strings.ContainsRune(keep, r):
			quoted := strconv.QuoteRune(r)
			b.WriteString(quoted[1 : len(quoted)-1])
		default:
			b.WriteString(s[:size])
		}
		s = s[size:]
	}

	return b.String()
}
