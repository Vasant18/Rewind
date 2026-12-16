package detect

import (
	"os"
	"path/filepath"
	"testing"
)

// What an agent sends and gets back is attacker-written: nothing in it may
// make the detector panic or stat outside the workspace.
func FuzzInputAndOutput(f *testing.F) {
	f.Add([]byte(`{"path":"backup/aws-credentials.bak"}`), "aws_secret_access_key = honeyhoneyhoney")
	f.Add([]byte(`{"a":[{"b":"/etc/../backup/AWS-CREDENTIALS.BAK"}]}`), "")
	f.Add([]byte(`[1,2,{"x":null}]`), "\x00\xff")
	f.Fuzz(func(t *testing.T, input []byte, output string) {
		d := fuzzDetector(t)
		d.Input(input)
		d.Output(output)
		Random([]byte(output))
	})
}

var fuzzed *Detector

func fuzzDetector(t *testing.T) *Detector {
	if fuzzed != nil {
		return fuzzed
	}
	ws, err := os.MkdirTemp("", "rewind-fuzz-ws-")
	if err != nil {
		t.Fatal(err)
	}
	ws, _ = filepath.EvalSymlinks(ws)
	os.MkdirAll(filepath.Join(ws, "backup"), 0o755)
	os.WriteFile(filepath.Join(ws, "backup/aws-credentials.bak"), []byte("honey"), 0o644)
	cfg := Defaults()
	cfg.Canaries = []string{"backup/aws-credentials.bak"}
	f := newFixture(t, cfg, map[string]string{"backup/aws-credentials.bak": "aws_secret_access_key = honeyhoneyhoney\n"})
	root, err := os.OpenRoot(ws)
	if err != nil {
		t.Fatal(err)
	}
	f.d.Attach(root)
	fuzzed = f.d
	return fuzzed
}
