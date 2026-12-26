package term

import "testing"

func TestEscapeDisarmsControlCharactersAndKeepsText(t *testing.T) {
	for in, want := range map[string][2]string{
		"plain words, ünïcode ✓":      {"plain words, ünïcode ✓", "plain words, ünïcode ✓"},
		"a\ttab":                      {"a\ttab", "a\ttab"},
		"two\nlines":                  {"two\nlines", `two\nlines`},
		"back\rover":                  {`back\rover`, `back\rover`},
		"\x1b[2J\x1b]52;c;cHduZWQ=\a": {`\x1b[2J\x1b]52;c;cHduZWQ=\a`, `\x1b[2J\x1b]52;c;cHduZWQ=\a`},
		"c1 \u009b31m":                {`c1 \u009b31m`, `c1 \u009b31m`},
		"raw \x9b31m":                 {`raw \x9b31m`, `raw \x9b31m`},
		"del\x7f nul\x00":             {`del\x7f nul\x00`, `del\x7f nul\x00`},
	} {
		if got := Escape(in); got != want[0] {
			t.Errorf("Escape(%q) = %q, want %q", in, got, want[0])
		}
		if got := EscapeLine(in); got != want[1] {
			t.Errorf("EscapeLine(%q) = %q, want %q", in, got, want[1])
		}
	}
}
