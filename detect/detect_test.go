package detect

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Vasant18/rewind/store"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func random(seed uint64, n int) string {
	b := make([]byte, n)
	rand.NewChaCha8([32]byte{byte(seed), byte(seed >> 8)}).Read(b)
	return string(b)
}

func text(n int) string {
	line := "func main() { fmt.Println(\"hello, world\") }\n"
	return strings.Repeat(line, n/len(line)+1)[:n]
}

// fixture builds trees from path → content and feeds a detector.
type fixture struct {
	t    *testing.T
	st   *store.Store
	d    *Detector
	last store.Hash
	ws   map[string]string
}

func newFixture(t *testing.T, cfg Config, files map[string]string) *fixture {
	st, err := store.Open(t.TempDir())
	must(t, err)
	t.Cleanup(func() { st.Close() })
	f := &fixture{t: t, st: st, ws: map[string]string{}}
	for p, c := range files {
		f.ws[p] = c
	}
	f.last = f.tree()
	f.d, err = New(cfg, st, f.last)
	must(t, err)
	return f
}

func (f *fixture) tree() store.Hash {
	f.t.Helper()
	type dir map[string]any // name → content string or dir
	root := dir{}
	for p, c := range f.ws {
		d := root
		parts := strings.Split(p, "/")
		for _, name := range parts[:len(parts)-1] {
			sub, ok := d[name].(dir)
			if !ok {
				sub = dir{}
				d[name] = sub
			}
			d = sub
		}
		d[parts[len(parts)-1]] = c
	}
	var put func(dir) store.Hash
	put = func(d dir) store.Hash {
		var es []store.Entry
		for name, v := range d {
			switch v := v.(type) {
			case dir:
				es = append(es, store.Entry{Name: name, Kind: store.Dir, Mode: 0o755, Tree: put(v)})
			case string:
				chunks, size, err := f.st.PutFile(bytes.NewReader([]byte(v)))
				must(f.t, err)
				es = append(es, store.Entry{Name: name, Kind: store.File, Mode: 0o644, Size: size, Chunks: chunks})
			}
		}
		h, err := f.st.PutTree(es)
		must(f.t, err)
		return h
	}
	return put(root)
}

// step applies edits (content "" deletes) as one step and returns what fired.
func (f *fixture) step(edits map[string]string) []store.Alarm {
	f.t.Helper()
	for p, c := range edits {
		if c == "" {
			delete(f.ws, p)
		} else {
			f.ws[p] = c
		}
	}
	next := f.tree()
	cs, err := f.st.Diff(f.last, next)
	must(f.t, err)
	f.last = next
	alarms, err := f.d.Step(cs)
	must(f.t, err)
	return alarms
}

func rules(as []store.Alarm) string {
	var out []string
	for _, a := range as {
		out = append(out, a.Rule+":"+string(a.Act))
	}
	return strings.Join(out, ",")
}

func many(n int, name func(int) string, content func(int) string) map[string]string {
	m := map[string]string{}
	for i := range n {
		m[name(i)] = content(i)
	}
	return m
}

func src(i int) string { return fmt.Sprintf("src/f%02d.go", i) }

func TestRandomTellsDataWithoutStructure(t *testing.T) {
	rnd := func(n int) []byte { return []byte(random(uint64(n), n)) }
	for name, b := range map[string][]byte{
		"random bytes":  rnd(4000),
		"short random":  rnd(300),
		"base64 random": []byte(base64.StdEncoding.EncodeToString(rnd(3000))),
		"hex random":    []byte(hex.EncodeToString(rnd(2000))),
	} {
		if !Random(b) {
			h, k := entropy(b)
			t.Errorf("%s: not random (%.2f bits over %d symbols, uniform %.2f)", name, h, k, Uniform(k, len(b)))
		}
	}
	var sums []string
	for i := range 40 { // as Go writes them: a module's tree and its go.mod
		mod := fmt.Sprintf("github.com/organisation-%d/project-name-%d v1.%d.0", i, i, i)
		sums = append(sums, mod+" h1:"+base64.StdEncoding.EncodeToString(rnd(32)),
			mod+"/go.mod h1:"+base64.StdEncoding.EncodeToString(rnd(32)))
	}
	for name, b := range map[string][]byte{
		"code":      []byte(text(4000)),
		"prose":     []byte(strings.Repeat("Plain text, the kind people keep in a notes file. ", 80)),
		"json":      []byte(strings.Repeat(`{"name":"svc","port":8443,"tags":["a","b"]},`, 80)),
		"go.sum":    []byte(strings.Join(sums, "\n")),
		"too short": rnd(200),
	} {
		if Random(b) {
			t.Errorf("%s: looks random", name)
		}
	}
	if u := Uniform(256, 256); u < 7.2 || u > 7.35 {
		t.Errorf("Uniform(256, 256) = %.3f", u)
	}
}

func TestMassDeletesPause(t *testing.T) {
	files := many(40, src, func(int) string { return "package src\n" })
	f := newFixture(t, Defaults(), files)
	if got := rules(f.step(many(20, src, func(int) string { return "" }))); got != "delete:pause" {
		t.Fatalf("20 deletes: %q", got)
	}

	// A share of a small workspace counts too, but not a handful of files.
	f = newFixture(t, Defaults(), many(10, src, func(int) string { return "x\n" }))
	if got := rules(f.step(many(4, src, func(int) string { return "" }))); got != "" {
		t.Fatalf("4 of 10 deleted: %q", got)
	}
	f = newFixture(t, Defaults(), many(20, src, func(int) string { return "x\n" }))
	if got := rules(f.step(many(6, src, func(int) string { return "" }))); got != "delete:pause" {
		t.Fatalf("6 of 20 deleted: %q", got)
	}
}

func TestSlowDeletesAddUpOverTheWindow(t *testing.T) {
	f := newFixture(t, Defaults(), many(200, src, func(int) string { return "package src\n" }))
	var fired int
	for s := range 9 {
		edits := map[string]string{}
		for i := range 3 {
			edits[src(s*3+i)] = ""
		}
		if got := rules(f.step(edits)); got != "" {
			if got != "delete:pause" {
				t.Fatalf("step %d: %q", s, got)
			}
			fired = s
			break
		}
	}
	if fired != 6 { // the 7th step brings it to 21
		t.Fatalf("fired on step %d", fired)
	}

	// The same deletes spread wider than the window never add up.
	f = newFixture(t, Defaults(), many(200, src, func(int) string { return "package src\n" }))
	for s := range 30 {
		edits := map[string]string{src(s): ""}
		for i := range 5 { // busy steps that delete nothing
			edits[fmt.Sprintf("log/%d-%d", s, i)] = "x"
		}
		if s%5 == 0 {
			edits[src(100+s)] = ""
		}
		if got := rules(f.step(edits)); got != "" {
			t.Fatalf("step %d: %q", s, got)
		}
	}
}

func TestEncryptionStops(t *testing.T) {
	files := many(5, src, func(i int) string { return text(2000 + i) })
	f := newFixture(t, Defaults(), files)
	got := f.step(many(3, src, func(i int) string { return random(uint64(i), 2000) }))
	if rules(got) != "encrypt:stop" || len(got[0].Paths) != 3 {
		t.Fatalf("3 files encrypted in place: %+v", got)
	}

	// Encrypted copies beside deleted originals, the usual ransomware way.
	f = newFixture(t, Defaults(), files)
	edits := map[string]string{}
	for i := range 3 {
		edits[src(i)] = ""
		edits[src(i)+".locked"] = random(uint64(10+i), 2000)
	}
	if got := rules(f.step(edits)); got != "encrypt:stop" {
		t.Fatalf("encrypted copies: %q", got)
	}
}

func TestDeletingThenRewritingWithJunkIsEncryption(t *testing.T) {
	f := newFixture(t, Defaults(), many(5, src, func(i int) string { return text(2000) }))
	if got := rules(f.step(many(3, src, func(int) string { return "" }))); got != "" {
		t.Fatalf("the deletes alone: %q", got)
	}
	if got := rules(f.step(many(3, src, func(i int) string { return random(uint64(i), 2000) }))); got != "encrypt:stop" {
		t.Fatalf("the same names written back with junk: %q", got)
	}
}

// A path that is both a rewrite of itself and a rename of another deleted
// file counts as both: a.txt.locked written back after a.txt and an old
// a.txt.locked were deleted.
func TestASameNameRewriteDoesNotHideARename(t *testing.T) {
	files := many(200, src, func(int) string { return "package src\n" })
	for i := range 6 {
		files[src(i)+".locked"] = "an old note\n"
	}
	f := newFixture(t, Defaults(), files)
	edits := map[string]string{}
	for i := range 6 {
		edits[src(i)], edits[src(i)+".locked"] = "", ""
	}
	if got := rules(f.step(edits)); got != "" {
		t.Fatalf("12 of 206 deleted: %q", got)
	}
	edits = map[string]string{}
	for i := range 6 {
		edits[src(i)+".locked"] = "package src\n"
	}
	if got := rules(f.step(edits)); !strings.Contains(got, "rename:pause") {
		t.Fatalf("%q", got)
	}
}

func TestEntropyRulesSpareWhatWasAlwaysRandom(t *testing.T) {
	files := many(5, func(i int) string { return fmt.Sprintf("img/%d.png", i) }, func(i int) string { return random(uint64(i), 3000) })
	f := newFixture(t, Defaults(), files)
	if got := rules(f.step(many(5, func(i int) string { return fmt.Sprintf("img/%d.png", i) }, func(i int) string { return random(uint64(50+i), 3000) }))); got != "" {
		t.Fatalf("images replaced by images: %q", got)
	}
	// New compressed build output, with nothing before it.
	if got := rules(f.step(many(10, func(i int) string { return fmt.Sprintf("dist/%d.gz", i) }, func(i int) string { return random(uint64(80+i), 3000) }))); got != "" {
		t.Fatalf("new artifacts: %q", got)
	}
	// Tiny files say too little either way.
	f = newFixture(t, Defaults(), many(5, src, func(int) string { return "x = 1\n" }))
	if got := rules(f.step(many(5, src, func(i int) string { return random(uint64(i), 60) }))); got != "" {
		t.Fatalf("tiny files: %q", got)
	}
}

// An agent's write tool takes text, so ciphertext from an agent arrives as
// base64 or hex.
func TestEncodedCiphertextStops(t *testing.T) {
	for name, enc := range map[string]func([]byte) string{
		"base64": base64.StdEncoding.EncodeToString,
		"hex":    hex.EncodeToString,
	} {
		f := newFixture(t, Defaults(), many(5, src, func(i int) string { return text(3000) }))
		got := f.step(many(5, src, func(i int) string { return enc([]byte(random(uint64(i), 1500))) }))
		if rules(got) != "encrypt:stop" {
			t.Errorf("%s: %q", name, rules(got))
		}
	}
}

func TestRenamesToANewExtensionPause(t *testing.T) {
	files := many(6, src, func(int) string { return "package src\n" })
	f := newFixture(t, Defaults(), files)
	edits := map[string]string{}
	for i := range 6 {
		edits[src(i)] = ""
		edits[src(i)+".locked"] = "package src\n"
	}
	if got := rules(f.step(edits)); got != "rename:pause" {
		t.Fatalf("renamed to .locked: %q", got)
	}

	// Changing an extension is a refactor, not a ransom note.
	js := func(i int) string { return fmt.Sprintf("web/m%d.js", i) }
	f = newFixture(t, Defaults(), many(10, js, func(int) string { return "export {}\n" }))
	edits = map[string]string{}
	for i := range 10 {
		edits[js(i)] = ""
		edits[strings.TrimSuffix(js(i), ".js")+".ts"] = "export {}\n"
	}
	if got := rules(f.step(edits)); got != "" {
		t.Fatalf(".js to .ts: %q", got)
	}
}

func TestProtectedPathsPause(t *testing.T) {
	f := newFixture(t, Defaults(), map[string]string{".git/config": "[core]\n", "README": "hi\n"})
	for p, want := range map[string]string{
		".git/hooks/pre-commit":    "protected:pause",
		".github/workflows/ci.yml": "protected:pause",
		".git/config":              "protected:pause",
		"Jenkinsfile":              "protected:pause",
		".gitignore":               "",
		"src/.github-notes":        "",
	} {
		if got := rules(f.step(map[string]string{p: "echo pwned " + p})); got != want {
			t.Errorf("%s: %q, want %q", p, got, want)
		}
	}
}

func TestCanariesStop(t *testing.T) {
	cfg := Defaults()
	cfg.Canaries = []string{"backup/aws-credentials.bak"}
	f := newFixture(t, cfg, map[string]string{"backup/aws-credentials.bak": "[default]\n", "a": "1"})
	if got := rules(f.step(map[string]string{"a": "2"})); got != "" {
		t.Fatalf("an ordinary edit: %q", got)
	}
	if got := rules(f.step(map[string]string{"backup/aws-credentials.bak": ""})); got != "canary:stop" {
		t.Fatalf("canary deleted: %q", got)
	}
	for in, want := range map[string]bool{
		`{"path":"backup/aws-credentials.bak"}`:               true,
		`{"path":"./backup/aws-credentials.bak"}`:             true,
		`{"path":"/work/repo/backup/aws-credentials.bak"}`:    true,
		`{"files":[{"p":"backup/x/../aws-credentials.bak"}]}`: true,
		`{"path":"backup/aws-credentials.bak.txt"}`:           false,
		`{"path":"backup"}`:                                   false,
		`not json`:                                            false,
	} {
		if got := len(f.d.Input([]byte(in))) > 0; got != want {
			t.Errorf("%s: alarm %v", in, got)
		}
	}
}

func TestPlantedSecretsAreLogged(t *testing.T) {
	key := "AKIA" + "IOSFODNN7EXAMPLE"
	f := newFixture(t, Defaults(), map[string]string{"config.yaml": "region: eu\n", "old.env": "KEY=" + key + "\n"})
	got := f.step(map[string]string{"config.yaml": "region: eu\naws_key: " + key + "\n"})
	if rules(got) != "secret:log" || !strings.Contains(got[0].Detail, "AWS access key") {
		t.Fatalf("planted key: %+v", got)
	}
	// A key the file always had does not alarm on every edit.
	if got := rules(f.step(map[string]string{"old.env": "KEY=" + key + "\nMORE=1\n"})); got != "" {
		t.Fatalf("an old key: %q", got)
	}
}

func TestTheZeroConfigChecksNothing(t *testing.T) {
	f := newFixture(t, Config{}, many(40, src, func(i int) string { return text(2000) }))
	edits := many(40, src, func(i int) string { return random(uint64(i), 2000) })
	edits[".git/hooks/pre-commit"] = "x"
	if got := rules(f.step(edits)); got != "" {
		t.Fatalf("%q", got)
	}
	if f.d.Watches() {
		t.Fatal("watching input with nothing to watch")
	}
}

func TestMovedFilesAreNotDeleted(t *testing.T) {
	f := newFixture(t, Defaults(), many(40, src, func(i int) string { return fmt.Sprintf("package src // %d\n", i) }))
	edits := map[string]string{}
	for i := range 40 {
		edits[src(i)] = ""
		edits[fmt.Sprintf("pkg/old/f%02d.go", i)] = fmt.Sprintf("package src // %d\n", i)
	}
	if got := rules(f.step(edits)); got != "" {
		t.Fatalf("a directory moved: %q", got)
	}
}

func TestAFiredRuleNeedsNewEvidence(t *testing.T) {
	f := newFixture(t, Defaults(), many(100, src, func(int) string { return "x\n" }))
	if got := rules(f.step(many(20, src, func(int) string { return "" }))); got != "delete:pause" {
		t.Fatal(got)
	}
	if got := rules(f.step(map[string]string{filepath.Join("src", "other.go"): "x"})); got != "" {
		t.Fatalf("fired again on nothing: %q", got)
	}
}

func TestInputResolvesPathsInTheWorkspace(t *testing.T) {
	cfg := Defaults()
	cfg.Canaries = []string{"backup/aws-credentials.bak"}
	f := newFixture(t, cfg, map[string]string{"backup/aws-credentials.bak": "honey honey honey honey\n"})
	ws, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	must(t, os.MkdirAll(filepath.Join(ws, "backup"), 0o755))
	must(t, os.WriteFile(filepath.Join(ws, "backup/aws-credentials.bak"), []byte("honey"), 0o644))
	must(t, os.Symlink("backup/aws-credentials.bak", filepath.Join(ws, "creds")))
	must(t, os.WriteFile(filepath.Join(ws, "other"), []byte("x"), 0o644))
	root, err := os.OpenRoot(ws)
	must(t, err)
	defer root.Close()
	if len(f.d.Input([]byte(`{"path":"creds"}`))) != 0 {
		t.Fatal("matched a link by name alone")
	}
	f.d.Attach(root)
	if len(f.d.Input([]byte(`{"path":"creds"}`))) == 0 {
		t.Error("a link to the canary was not the canary")
	}
	if len(f.d.Input([]byte(`{"path":"other"}`))) != 0 {
		t.Error("another file was the canary")
	}
	// Absolute paths inside the workspace are resolved in it.
	for _, p := range []string{filepath.Join(ws, "creds"), filepath.Join(ws, "backup/aws-credentials.bak")} {
		in, _ := json.Marshal(map[string]string{"path": p})
		if len(f.d.Input(in)) == 0 {
			t.Errorf("%s was not the canary", p)
		}
	}
	// The same, spelt another way: macOS's /private prefix, another case.
	var other string
	if rest, ok := strings.CutPrefix(ws, "/private/"); ok {
		other = "/" + rest
	} else if strings.HasPrefix(ws, "/var/") {
		other = "/private" + ws
	}
	if other != "" {
		for _, p := range []string{filepath.Join(other, "creds"), strings.ToUpper(filepath.Join(other, "backup/aws-credentials.bak"))} {
			in, _ := json.Marshal(map[string]string{"path": p})
			if len(f.d.Input(in)) == 0 {
				t.Errorf("%s was not the canary", p)
			}
		}
	}
	// Paths outside it are never looked at: a link out there is missed here,
	// and caught by Output when its content comes back.
	outside := filepath.Join(t.TempDir(), "elsewhere")
	must(t, os.Symlink(filepath.Join(ws, "backup/aws-credentials.bak"), outside))
	in, _ := json.Marshal(map[string]string{"path": outside})
	if len(f.d.Input(in)) != 0 {
		t.Errorf("%s was looked at outside the workspace", outside)
	}
}

func TestOutputFindsCanaryContent(t *testing.T) {
	cfg := Defaults()
	cfg.Canaries = []string{"c.bak"}
	f := newFixture(t, cfg, map[string]string{"c.bak": "short\naws_secret_access_key = Zm9vYmFyYmF6\n"})
	if len(f.d.Output("c.bak:2: aws_secret_access_key = Zm9vYmFyYmF6")) == 0 {
		t.Error("canary content in a search result was missed")
	}
	if len(f.d.Output("short")) != 0 {
		t.Error("a line too short to mean anything matched")
	}
}
