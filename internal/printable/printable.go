// Package printable makes text from outside, such as a file name an agent
// chose, safe to show on a terminal or put in a log line.
package printable

import (
	"strings"
	"unicode"
)

// Hidden reports runes a reader cannot see or that move or reorder text:
// controls (escape sequences, carriage return), format characters (bidi,
// zero-width, tags), line and paragraph separators, private-use and unassigned
// code points, variation selectors and fillers.
func Hidden(r rune) bool {
	// the first two are printable but draw nothing: braille blank, null notehead
	return !unicode.IsPrint(r) || r == 0x2800 || r == 0x1d159 ||
		unicode.In(r, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point)
}

// Line is s for one line of output: every hidden rune and every invalid UTF-8
// byte becomes "?". A tab stays.
func Line(s string) string { return replace(s, false) }

// Text is Line for a body with lines of its own: "\n" stays.
func Text(s string) string { return replace(s, true) }

func replace(s string, newlines bool) string {
	return strings.Map(func(r rune) rune {
		if r == '\t' || (newlines && r == '\n') || !Hidden(r) && r != unicode.ReplacementChar {
			return r
		}
		return '?'
	}, strings.ToValidUTF8(s, "?"))
}
