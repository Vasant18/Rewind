package printable

import (
	"strings"
	"testing"
	"unicode/utf8"
)

var hiddenRunes = map[string]rune{
	"braille blank": 0x2800, "null notehead": 0x1d159, "zero width space": 0x200b,
	"zero width non-joiner": 0x200c, "zero width joiner": 0x200d, "left-to-right mark": 0x200e,
	"right-to-left mark": 0x200f, "embedding": 0x202a, "override": 0x202e, "isolate": 0x2066,
	"pop isolate": 0x2069, "line separator": 0x2028, "paragraph separator": 0x2029,
	"next line": 0x85, "byte order mark": 0xfeff, "hangul filler": 0x3164,
	"variation selector": 0xfe0f, "tag": 0xe0041, "private use": 0xe000, "unassigned": 0x378,
	"carriage return": '\r', "escape": 0x1b, "nul": 0, "delete": 0x7f, "bell": 7,
}

func TestEveryHiddenCharacterIsReplaced(t *testing.T) {
	for name, r := range hiddenRunes {
		if got := Line("a" + string(r) + "b"); got != "a?b" {
			t.Errorf("%s (U+%04X): %q", name, r, got)
		}
		if got := Text("a" + string(r) + "b"); r != '\n' && got != "a?b" {
			t.Errorf("%s (U+%04X) in text: %q", name, r, got)
		}
		if !Hidden(r) {
			t.Errorf("%s (U+%04X) is not hidden", name, r)
		}
	}
}

func TestEscapeSequenceAndBadUTF8(t *testing.T) {
	if got := Line("\x1b[31mred\x00 bad\xff"); got != "?[31mred? bad?" {
		t.Errorf("%q", got)
	}
}

func TestLineAndTextKeepWhatTheyShould(t *testing.T) {
	if got := Line("na\u00efve \u65e5\ttab"); got != "na\u00efve \u65e5\ttab" {
		t.Errorf("%q", got)
	}
	if got := Text("one\ntwo\r\nthree"); got != "one\ntwo?\nthree" {
		t.Errorf("%q", got)
	}
	if got := Line("one\ntwo"); got != "one?two" {
		t.Errorf("%q", got)
	}
}

func FuzzLineLeavesNothingHidden(f *testing.F) {
	for _, s := range []string{"a", "a\x1bb", "\u202e", "\u2800"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		out := Line(s)
		if !utf8.ValidString(out) {
			t.Fatalf("%q is not UTF-8", out)
		}
		for _, r := range out {
			if r != '\t' && Hidden(r) && r != utf8.RuneError {
				t.Fatalf("%q holds %U", out, r)
			}
		}
		if strings.ContainsAny(out, "\r\n") {
			t.Fatalf("%q has a line break", out)
		}
	})
}
