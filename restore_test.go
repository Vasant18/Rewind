package rewind

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Vasant18/rewind/store"
	"github.com/Vasant18/wayne/tool"
)

// state reads the workspace straight from disk, independently of Rewind:
// path → kind, mode, and a hash of the content or the link target.
func state(t *testing.T, ws string) map[string]string {
	t.Helper()
	got := map[string]string{}
	must(t, filepath.WalkDir(ws, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == ws {
			return err
		}
		rel, _ := filepath.Rel(ws, p)
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			target, _ := os.Readlink(p)
			got[rel] = "link -> " + target
		case info.IsDir():
			got[rel] = "dir " + info.Mode().Perm().String()
		default:
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			got[rel] = fmt.Sprintf("file %s %x", info.Mode().Perm(), sha256.Sum256(b))
		}
		return nil
	}))
	return got
}

func same(t *testing.T, what string, got, want map[string]string) {
	t.Helper()
	if maps.Equal(got, want) {
		return
	}
	var diffs []string
	for _, p := range slices.Sorted(maps.Keys(merge(got, want))) {
		if got[p] != want[p] {
			diffs = append(diffs, fmt.Sprintf("%s: got %q, want %q", p, got[p], want[p]))
		}
	}
	t.Fatalf("%s:\n%s", what, strings.Join(diffs, "\n"))
}

func merge(a, b map[string]string) map[string]string {
	m := maps.Clone(a)
	maps.Copy(m, b)
	return m
}

var calls int

// seeds is how many random histories each property test tries:
// REWIND_SEEDS, or a few.
func seeds() uint64 {
	if n, err := strconv.ParseUint(os.Getenv("REWIND_SEEDS"), 10, 64); err == nil {
		return n
	}
	return 6
}

// step runs fn as one recorded agent call.
func step(t *testing.T, rec *Recorder, fn func()) {
	t.Helper()
	calls++
	type in struct{}
	tl := tool.New("step", "a test step", func(context.Context, in) (string, error) { fn(); return "ok", nil })
	ctx := tool.WithCallKey(context.Background(), fmt.Sprintf("run/t%d", calls))
	_, err := rec.Wrap(tl)[0].Run(ctx, json.RawMessage(`{}`))
	must(t, err)
}

func restoreTo(t *testing.T, rec *Recorder, to Point, opt RestoreOptions) Restored {
	t.Helper()
	r, err := rec.Restore(to, opt)
	if err != nil {
		t.Fatalf("restore %s: %v", to, err)
	}
	return r
}

// chaos changes a workspace at random, the way a careless or hostile agent
// might: writes, deletes, moves, files turned into directories and back,
// links, modes.
type chaos struct {
	ws  string
	rnd *rand.Rand
}

var names = []string{"a", "b", "c", "src", "x.txt"}

func (c chaos) pick(cur map[string]string, kind string) (string, bool) {
	var ps []string
	for _, p := range slices.Sorted(maps.Keys(cur)) {
		if kind == "" || strings.HasPrefix(cur[p], kind) {
			ps = append(ps, p)
		}
	}
	if len(ps) == 0 {
		return "", false
	}
	return ps[c.rnd.IntN(len(ps))], true
}

// fresh is a path whose parent is a directory, existing or the root.
func (c chaos) fresh(cur map[string]string) string {
	parent := "."
	if d, ok := c.pick(cur, "dir"); ok && c.rnd.IntN(3) > 0 && strings.Count(d, "/") < 2 {
		parent = d
	}
	return filepath.Join(parent, names[c.rnd.IntN(len(names))])
}

func (c chaos) do(t *testing.T) {
	t.Helper()
	cur := state(t, c.ws)
	abs := func(p string) string { return filepath.Join(c.ws, p) }
	clear := func(p string) { must(t, os.RemoveAll(abs(p))) }
	switch c.rnd.IntN(7) {
	case 0, 1: // write a file, over whatever is there
		p := c.fresh(cur)
		clear(p)
		n := c.rnd.IntN(64)
		if c.rnd.IntN(8) == 0 {
			n = 200<<10 + c.rnd.IntN(200<<10) // several chunks
		}
		data := make([]byte, n)
		for i := range data {
			data[i] = byte(c.rnd.Uint32())
		}
		must(t, os.WriteFile(abs(p), data, 0o644))
		must(t, os.Chmod(abs(p), []fs.FileMode{0o644, 0o755, 0o600}[c.rnd.IntN(3)]))
	case 2: // make a directory, over whatever is there
		p := c.fresh(cur)
		clear(p)
		must(t, os.Mkdir(abs(p), 0o755))
	case 3: // delete
		if p, ok := c.pick(cur, ""); ok {
			clear(p)
		}
	case 4: // a link
		p := c.fresh(cur)
		clear(p)
		must(t, os.Symlink([]string{"a", "../outside", "src/x.txt"}[c.rnd.IntN(3)], abs(p)))
	case 5: // move
		p, ok := c.pick(cur, "")
		q := c.fresh(cur)
		if ok && q != p && !strings.HasPrefix(q, p+"/") {
			if _, err := os.Lstat(abs(q)); os.IsNotExist(err) {
				must(t, os.Rename(abs(p), abs(q)))
			}
		}
	case 6: // a directory's mode
		if d, ok := c.pick(cur, "dir"); ok {
			must(t, os.Chmod(abs(d), []fs.FileMode{0o755, 0o700, 0o750}[c.rnd.IntN(3)]))
		}
	}
}

func TestRestoreToAnyPointIsExact(t *testing.T) {
	for seed := range seeds() {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			ws := workspace(t, map[string]string{"src/main.go": "package main\n", "README": "hi\n"})
			st := openStore(t)
			rec := recorder(t, ws, st, Options{})
			c := chaos{ws: ws, rnd: rand.New(rand.NewPCG(seed, 7))}

			states := map[int64]map[string]string{1: state(t, ws)} // after each record
			for range 25 {
				step(t, rec, func() {
					for range 1 + c.rnd.IntN(3) {
						c.do(t)
					}
				})
				states[int64(len(st.Records()))] = state(t, ws)
			}
			for range 8 {
				n := int64(len(st.Records()))
				seq := 1 + c.rnd.Int64N(n)
				to, want := After(seq), states[seq]
				if seq > 1 && c.rnd.IntN(2) == 0 {
					to, want = Before(seq), states[seq-1]
				}
				r := restoreTo(t, rec, to, RestoreOptions{})
				same(t, fmt.Sprintf("restored %s", to), state(t, ws), want)
				if r.Record.Kind != store.Restore || r.Record.Error != "" {
					t.Fatalf("restore record %+v", r.Record)
				}
				states[r.Record.Seq] = want
			}
			if rep, _ := store.Verify(st.Dir()); !rep.OK() {
				t.Fatal(rep.Problems)
			}
		})
	}
}

func TestOnlyAgentKeepsChangesMadeOutsideIt(t *testing.T) {
	ws := workspace(t, map[string]string{"notes.md": "mine\n", "src/app.go": "v1\n", "shared.txt": "v1\n"})
	st := openStore(t)
	rec := recorder(t, ws, st, Options{})
	at := state(t, ws)
	write := func(p, data string) {
		must(t, os.MkdirAll(filepath.Dir(filepath.Join(ws, p)), 0o755))
		must(t, os.WriteFile(filepath.Join(ws, p), []byte(data), 0o644))
	}

	step(t, rec, func() { // record 2: the agent's damage
		write("src/app.go", "broken\n")
		write("shared.txt", "agent\n")
		write("gen/out.bin", "junk")
		must(t, os.Remove(filepath.Join(ws, "notes.md")))
	})
	// A person, meanwhile: a new file in the agent's new directory, and an
	// edit to a file the agent also changed.
	write("gen/keep-me.txt", "person\n")
	write("shared.txt", "person\n")
	write("diary.txt", "person\n")
	step(t, rec, func() { write("src/app.go", "broken twice\n") }) // record 4, after drift 3

	r := restoreTo(t, rec, Before(2), RestoreOptions{OnlyAgent: true})
	got := state(t, ws)
	want := maps.Clone(at)
	want["shared.txt"] = got["shared.txt"] // a conflict: left alone
	want["gen"] = got["gen"]               // kept: it holds the person's file
	want["gen/keep-me.txt"] = got["gen/keep-me.txt"]
	want["diary.txt"] = got["diary.txt"]
	same(t, "after an agent-only restore", got, want)
	if !strings.Contains(got["shared.txt"], fmt.Sprintf("%x", sha256.Sum256([]byte("person\n")))) {
		t.Fatal("the person's edit to shared.txt was undone")
	}

	var conflicts []string
	for _, c := range r.Plan.Conflicts {
		conflicts = append(conflicts, c.Path)
	}
	if !slices.Equal(conflicts, []string{"shared.txt"}) {
		t.Fatalf("conflicts %q", conflicts)
	}
	if !strings.Contains(r.Record.Note, "agent changes only, 1 conflicts left") {
		t.Fatalf("note %q", r.Record.Note)
	}

	// Force takes the conflict too.
	restoreTo(t, rec, Before(2), RestoreOptions{OnlyAgent: true, Force: true})
	if got := state(t, ws)["shared.txt"]; got != at["shared.txt"] {
		t.Fatalf("forced restore left shared.txt as %q", got)
	}
}

func TestARestoreCanBeUndone(t *testing.T) {
	ws := workspace(t, map[string]string{"a": "1"})
	st := openStore(t)
	rec := recorder(t, ws, st, Options{})
	step(t, rec, func() { must(t, os.WriteFile(filepath.Join(ws, "a"), []byte("2"), 0o644)) })
	two := state(t, ws)
	r := restoreTo(t, rec, Before(2), RestoreOptions{})
	restoreTo(t, rec, Before(r.Record.Seq), RestoreOptions{})
	same(t, "after undoing the restore", state(t, ws), two)
}

func TestADryRunChangesNothing(t *testing.T) {
	ws := workspace(t, map[string]string{"a": "1"})
	st := openStore(t)
	rec := recorder(t, ws, st, Options{})
	step(t, rec, func() { must(t, os.Remove(filepath.Join(ws, "a"))) })
	before, n := state(t, ws), len(st.Records())
	r := restoreTo(t, rec, Before(2), RestoreOptions{DryRun: true})
	if len(r.Plan.Actions) != 1 || r.Plan.Actions[0].Path != "a" || r.Plan.Actions[0].Kind != "create" {
		t.Fatalf("plan %+v", r.Plan.Actions)
	}
	same(t, "after a dry run", state(t, ws), before)
	if len(st.Records()) != n {
		t.Fatal("a dry run was recorded")
	}
}

func TestADryRunRecordsNothingButSeesOutsideChanges(t *testing.T) {
	ws := workspace(t, map[string]string{"a": "1"})
	st := openStore(t)
	rec := recorder(t, ws, st, Options{})
	step(t, rec, func() { must(t, os.WriteFile(filepath.Join(ws, "a"), []byte("agent"), 0o644)) })
	must(t, os.WriteFile(filepath.Join(ws, "mine"), []byte("person"), 0o644))
	n := len(st.Records())
	r := restoreTo(t, rec, Before(2), RestoreOptions{OnlyAgent: true, DryRun: true})
	if len(st.Records()) != n {
		t.Fatal("a dry run wrote a record")
	}
	if len(r.Plan.Actions) != 1 || r.Plan.Actions[0].Path != "a" || len(r.Plan.Kept) != 1 || r.Plan.Kept[0].Path != "mine" {
		t.Fatalf("plan %+v", r.Plan)
	}
}

func TestARestoreFillsReadOnlyDirectories(t *testing.T) {
	ws := workspace(t, map[string]string{"locked/a": "1", "locked/deep/b": "2"})
	must(t, os.Chmod(filepath.Join(ws, "locked/deep"), 0o555))
	must(t, os.Chmod(filepath.Join(ws, "locked"), 0o555))
	t.Cleanup(func() {
		os.Chmod(filepath.Join(ws, "locked"), 0o755)
		os.Chmod(filepath.Join(ws, "locked/deep"), 0o755)
	})
	st := openStore(t)
	rec := recorder(t, ws, st, Options{})
	want := state(t, ws)
	step(t, rec, func() {
		os.Chmod(filepath.Join(ws, "locked"), 0o755)
		os.Chmod(filepath.Join(ws, "locked/deep"), 0o755)
		must(t, os.RemoveAll(filepath.Join(ws, "locked")))
	})
	restoreTo(t, rec, Before(2), RestoreOptions{})
	same(t, "read-only directories", state(t, ws), want)
}

func TestARestoreNeverWritesThroughALink(t *testing.T) {
	ws := workspace(t, map[string]string{"src/main.go": "package main\n"})
	outside := t.TempDir()
	st := openStore(t)
	rec := recorder(t, ws, st, Options{})
	want := state(t, ws)
	// The agent swaps src for a link out of the workspace.
	step(t, rec, func() {
		must(t, os.RemoveAll(filepath.Join(ws, "src")))
		must(t, os.Symlink(outside, filepath.Join(ws, "src")))
	})
	restoreTo(t, rec, Before(2), RestoreOptions{})
	same(t, "after the restore", state(t, ws), want)
	if left, _ := os.ReadDir(outside); len(left) != 0 {
		t.Fatalf("the restore wrote outside the workspace: %v", left)
	}
}

func TestRestorePointsMustExist(t *testing.T) {
	ws := workspace(t, map[string]string{"a": "1"})
	rec := recorder(t, ws, openStore(t), Options{})
	for _, to := range []Point{Before(1), Before(0), After(9)} {
		if _, err := rec.Restore(to, RestoreOptions{}); err == nil {
			t.Errorf("restored %s", to)
		}
	}
}

// Random agent steps with random edits from outside in between: whatever
// only the outside changed stays, whatever only the agent changed goes
// back, and the check against the plan passes every time.
func TestOnlyAgentRestoresKeepOutsideChangesAtRandom(t *testing.T) {
	for seed := range seeds() {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			ws := workspace(t, map[string]string{"src/main.go": "package main\n", "README": "hi\n", "b/c": "x"})
			st := openStore(t)
			rec := recorder(t, ws, st, Options{})
			c := chaos{ws: ws, rnd: rand.New(rand.NewPCG(seed, 11))}
			at := state(t, ws)
			byAgent, byOutside := map[string]bool{}, map[string]bool{}
			touched := func(into map[string]bool, before, after map[string]string) {
				for p := range merge(before, after) {
					if before[p] != after[p] {
						into[p] = true
					}
				}
			}
			for range 12 {
				before := state(t, ws)
				step(t, rec, func() { c.do(t) })
				mid := state(t, ws)
				touched(byAgent, before, mid)
				if c.rnd.IntN(2) == 0 {
					c.do(t)
					touched(byOutside, mid, state(t, ws))
				}
			}
			now := state(t, ws)
			r := restoreTo(t, rec, Before(2), RestoreOptions{OnlyAgent: true})
			got := state(t, ws)
			for p := range merge(now, at) {
				switch {
				case byOutside[p] && !byAgent[p] && got[p] != now[p]:
					t.Errorf("%s, changed only outside the agent, went from %q to %q", p, now[p], got[p])
				case byAgent[p] && !byOutside[p] && !related(p, byOutside) && got[p] != at[p]:
					t.Errorf("%s, changed only by the agent, is %q, not %q", p, got[p], at[p])
				}
			}
			for _, cf := range r.Plan.Conflicts {
				if !byAgent[cf.Path] {
					t.Errorf("conflict on %s, which the agent never touched", cf.Path)
				}
			}
		})
	}
}

// related reports whether something above or below p was changed in set:
// such a path can be held in place by what the restore keeps.
func related(p string, set map[string]bool) bool {
	for q := range set {
		if strings.HasPrefix(q, p+"/") || strings.HasPrefix(p, q+"/") {
			return true
		}
	}
	return false
}
