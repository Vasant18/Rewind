package main

import (
	"strings"
	"testing"
)

const hiddenSet = "\x1b\r\u202e\u2800\U0001d159\u200b\u2028\u0085\ufeff\u3164\ufe0f\U000e0041\ue000\u0378\x00\u2066"

func TestCleanLeavesNothingHidden(t *testing.T) {
	for name, f := range map[string]func(string) string{"clean": clean, "cleanText": cleanText, "token": token} {
		out := f("a" + hiddenSet + "b")
		if strings.ContainsAny(out, hiddenSet) {
			t.Errorf("%s: %q holds a hidden character", name, out)
		}
	}
}
