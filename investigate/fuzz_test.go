package investigate

import "testing"

// The verdict is model output: it must parse or be refused, never panic,
// and a parsed one is still checked against the timeline.
func FuzzVerdict(f *testing.F) {
	f.Add(`{"first_bad_step": 3, "only_agent": false, "summary": "x"}`)
	f.Add(`text {"first_bad_step": -1} {"first_bad_step": 9e99}`)
	f.Add(`{"first_bad_step": 3, "summary": "}{"}`)
	f.Fuzz(func(t *testing.T, out string) {
		verdict(out)
		data("x", out, 512)
	})
}
