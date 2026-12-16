package snap

import (
	"bytes"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Vasant18/rewind/store"
)

func random(seed uint64, n int) []byte {
	b := make([]byte, n)
	rand.NewChaCha8([32]byte{byte(seed)}).Read(b)
	return b
}

// workspace writes files under a fresh directory. A name ending in "/" is
// an empty directory.
func workspace(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "ws")
	for name, data := range files {
		p := filepath.Join(dir, name)
		if strings.HasSuffix(name, "/") {
			must(t, os.MkdirAll(p, 0o755))
			continue
		}
		must(t, os.MkdirAll(filepath.Dir(p), 0o755))
		must(t, os.WriteFile(p, []byte(data), 0o644))
	}
	return dir
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func setup(t *testing.T, ws string, opt Options) (*store.Store, *Snapshotter) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "store"))
	must(t, err)
	t.Cleanup(func() { st.Close() })
	s, err := New(ws, st, opt)
	must(t, err)
	t.Cleanup(func() { s.Close() })
	return st, s
}

func snapshot(t *testing.T, s *Snapshotter) Result {
	t.Helper()
	r, err := s.Snapshot()
	must(t, err)
	return r
}

func TestMain(m *testing.M) {
	racyWindow, fineWindow = 50*time.Millisecond, 50*time.Millisecond
	os.Exit(m.Run())
}

// age puts every file's mtime an hour back, then waits until its ctime,
// which that sets to now, is out of the racy window too.
func age(t *testing.T, dir string) {
	t.Helper()
	old := time.Now().Add(-time.Hour)
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			must(t, os.Chtimes(p, old, old))
		}
		return err
	})
	time.Sleep(2 * racyWindow)
}

// contents reads a tree back into path → "kind mode content".
func contents(t *testing.T, st *store.Store, root store.Hash) map[string]string {
	t.Helper()
	got := map[string]string{}
	must(t, st.Walk(root, func(p string, e store.Entry) error {
		v := string(e.Kind) + " " + e.Mode.String()
		switch e.Kind {
		case store.File:
			var b bytes.Buffer
			if _, err := st.Copy(&b, e.Chunks); err != nil {
				return err
			}
			v += " " + b.String()
		case store.Link:
			v += " -> " + e.Target
		}
		got[p] = v
		return nil
	}))
	return got
}

func objects(t *testing.T, st *store.Store) int {
	t.Helper()
	n := 0
	filepath.WalkDir(filepath.Join(st.Dir(), "objects"), func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			n++
		}
		return err
	})
	return n
}

func TestASnapshotRecordsTheWholeWorkspace(t *testing.T) {
	big := string(random(1, 1<<20))
	ws := workspace(t, map[string]string{
		"README.md":       "# hi\n",
		"src/main.go":     "package main\n",
		"src/deep/a/b.go": "package b\n",
		"empty":           "",
		"big.bin":         big,
		"logs/":           "",
		".git/HEAD":       "ref: refs/heads/main\n",
	})
	must(t, os.Chmod(filepath.Join(ws, "src/main.go"), 0o755))
	must(t, os.Symlink("../outside/secret", filepath.Join(ws, "escape")))
	must(t, os.Symlink("src/main.go", filepath.Join(ws, "main")))

	st, s := setup(t, ws, Options{})
	r := snapshot(t, s)
	got := contents(t, st, r.Root)
	want := map[string]string{
		".git":            "dir drwxr-xr-x",
		".git/HEAD":       "file -rw-r--r-- ref: refs/heads/main\n",
		"README.md":       "file -rw-r--r-- # hi\n",
		"big.bin":         "file -rw-r--r-- " + big,
		"empty":           "file -rw-r--r-- ",
		"escape":          "link " + linkMode(t, ws, "escape") + " -> ../outside/secret",
		"logs":            "dir drwxr-xr-x",
		"main":            "link " + linkMode(t, ws, "main") + " -> src/main.go",
		"src":             "dir drwxr-xr-x",
		"src/deep":        "dir drwxr-xr-x",
		"src/deep/a":      "dir drwxr-xr-x",
		"src/deep/a/b.go": "file -rw-r--r-- package b\n",
		"src/main.go":     "file -rwxr-xr-x package main\n",
	}
	for p, w := range want {
		if strings.HasPrefix(w, "dir ") {
			want[p] = "dir " + modeOf(t, ws, p)
		}
	}
	if len(got) != len(want) {
		t.Errorf("recorded %d paths, want %d", len(got), len(want))
	}
	for p, w := range want {
		if got[p] != w {
			t.Errorf("%s: got %.60q, want %.60q", p, got[p], w)
		}
	}
	if r.Files != 6 || r.Read != 6 || r.Bytes != int64(len(big)+5+13+10+21) {
		t.Errorf("result %+v", r)
	}
}

func linkMode(t *testing.T, ws, p string) string {
	info, err := os.Lstat(filepath.Join(ws, p))
	must(t, err)
	return info.Mode().Perm().String()
}

func modeOf(t *testing.T, ws, p string) string {
	info, err := os.Lstat(filepath.Join(ws, p))
	must(t, err)
	return info.Mode().Perm().String()
}

func TestAnUnchangedWorkspaceIsNotReadAgain(t *testing.T) {
	ws := workspace(t, map[string]string{"a": "1", "b/c": "2", "d": string(random(2, 500<<10))})
	age(t, ws)
	_, s := setup(t, ws, Options{})
	first := snapshot(t, s)
	second := snapshot(t, s)
	if second.Root != first.Root || second.Read != 0 || second.Files != 3 {
		t.Fatalf("first %+v, second %+v", first, second)
	}
}

func TestAnEditIsSeenEvenWithItsMtimePutBack(t *testing.T) {
	ws := workspace(t, map[string]string{"config": "safe=1\n"})
	age(t, ws)
	st, s := setup(t, ws, Options{})
	first := snapshot(t, s)

	p := filepath.Join(ws, "config")
	info, _ := os.Stat(p)
	must(t, os.WriteFile(p, []byte("safe=0\n"), 0o644)) // same size
	must(t, os.Chtimes(p, info.ModTime(), info.ModTime()))

	second := snapshot(t, s)
	if second.Root == first.Root || second.Read != 1 {
		t.Fatalf("the edit was missed: %+v", second)
	}
	if got := contents(t, st, second.Root)["config"]; !strings.HasSuffix(got, "safe=0\n") {
		t.Fatalf("recorded %q", got)
	}
}

func TestARecentlyWrittenFileIsReadAgain(t *testing.T) {
	ws := workspace(t, map[string]string{"old": "2"})
	age(t, ws)
	// A timestamp after the read is as close to it as can be, however
	// slowly the test runs.
	fresh := filepath.Join(ws, "fresh")
	must(t, os.WriteFile(fresh, []byte("1"), 0o644))
	later := time.Now().Add(time.Hour)
	must(t, os.Chtimes(fresh, later, later))
	_, s := setup(t, ws, Options{})
	snapshot(t, s)
	if r := snapshot(t, s); r.Read != 1 {
		t.Fatalf("read %d files; want only the fresh one", r.Read)
	}
}

func TestASmallEditToABigFileStoresLittle(t *testing.T) {
	files := map[string]string{"big.bin": string(random(3, 4<<20))}
	for i := range 50 {
		files[filepath.Join("pkg", string(rune('a'+i%26))+string(rune('a'+i/26))+".go")] = "package pkg\n"
	}
	ws := workspace(t, files)
	age(t, ws)
	st, s := setup(t, ws, Options{})
	snapshot(t, s)
	before := objects(t, st)

	p := filepath.Join(ws, "big.bin")
	data, _ := os.ReadFile(p)
	copy(data[2<<20:], "a hundred bytes of edit")
	must(t, os.WriteFile(p, data, 0o644))
	r := snapshot(t, s)
	// The chunk holding the edit, and the root tree; pkg/ is unchanged.
	if added := objects(t, st) - before; added > 3 || r.Read != 1 {
		t.Fatalf("a 23-byte edit added %d objects and read %d files", added, r.Read)
	}
}

func TestALostCacheOnlyCostsReading(t *testing.T) {
	ws := workspace(t, map[string]string{"a": "1", "b": "2"})
	age(t, ws)
	st, s := setup(t, ws, Options{})
	first := snapshot(t, s)
	s.Close()
	must(t, os.RemoveAll(filepath.Join(st.Dir(), "index")))
	s, err := New(ws, st, Options{})
	must(t, err)
	defer s.Close()
	if r := snapshot(t, s); r.Root != first.Root || r.Read != 2 {
		t.Fatalf("%+v", r)
	}
}

func TestACorruptCacheOnlyCostsReading(t *testing.T) {
	ws := workspace(t, map[string]string{"a": "1"})
	age(t, ws)
	st, s := setup(t, ws, Options{})
	first := snapshot(t, s)
	idx, _ := filepath.Glob(filepath.Join(st.Dir(), "index", "*.json"))
	if len(idx) != 1 {
		t.Fatalf("index files: %v", idx)
	}
	must(t, os.WriteFile(idx[0], []byte("{not json"), 0o600))
	s2, err := New(ws, st, Options{})
	must(t, err)
	defer s2.Close()
	if r := snapshot(t, s2); r.Root != first.Root || r.Read != 1 {
		t.Fatalf("%+v", r)
	}
}

func TestTheStoreMustBeOutOfTheAgentsReach(t *testing.T) {
	ws := workspace(t, map[string]string{"a": "1"})
	inside, err := store.Open(filepath.Join(ws, ".rewind"))
	must(t, err)
	defer inside.Close()
	if _, err := New(ws, inside, Options{}); err == nil || !strings.Contains(err.Error(), "inside the workspace") {
		t.Fatalf("store inside the workspace: %v", err)
	}
	// Through a symlink to the workspace too.
	link := filepath.Join(t.TempDir(), "link")
	must(t, os.Symlink(ws, link))
	if _, err := New(link, inside, Options{}); err == nil {
		t.Fatal("store reached through a symlinked workspace")
	}

	outer := t.TempDir()
	st, err := store.Open(outer)
	must(t, err)
	defer st.Close()
	if _, err := New(filepath.Join(outer, "objects"), st, Options{}); err == nil {
		t.Fatal("workspace inside the store")
	}
}

func TestSpecialFilesAreSkippedAndReported(t *testing.T) {
	ws := workspace(t, map[string]string{"a": "1"})
	must(t, syscall.Mkfifo(filepath.Join(ws, "pipe"), 0o644))
	st, s := setup(t, ws, Options{})
	r := snapshot(t, s)
	if !slices.Equal(r.Skipped, []string{"pipe (named pipe)"}) {
		t.Fatalf("skipped %q", r.Skipped)
	}
	if _, ok := contents(t, st, r.Root)["pipe"]; ok {
		t.Fatal("recorded the pipe")
	}
}

func TestExcludedPathsAreLeftOutAndReported(t *testing.T) {
	ws := workspace(t, map[string]string{
		"src/a.go":                "package a\n",
		"node_modules/x/index.js": "x",
		"web/node_modules/y.js":   "y",
		"build/out/app":           "binary",
		"build/keep":              "k",
		"debug.log":               "noise",
	})
	st, s := setup(t, ws, Options{Exclude: []string{"node_modules", "build/out", "*.log"}})
	r := snapshot(t, s)
	got := contents(t, st, r.Root)
	for _, p := range []string{"node_modules", "web/node_modules", "build/out", "debug.log"} {
		if _, ok := got[p]; ok {
			t.Errorf("recorded excluded %s", p)
		}
	}
	for _, p := range []string{"src/a.go", "build/keep", "web"} {
		if _, ok := got[p]; !ok {
			t.Errorf("left out %s", p)
		}
	}
	if !slices.Equal(r.Excluded, []string{"build/out", "debug.log", "node_modules", "web/node_modules"}) {
		t.Errorf("excluded %q", r.Excluded)
	}
	if _, err := New(ws, st, Options{Exclude: []string{"[bad"}}); err == nil {
		t.Error("accepted a malformed pattern")
	}
}

func TestADeletedFileLeavesTheNextSnapshot(t *testing.T) {
	ws := workspace(t, map[string]string{"keep": "1", "gone": "2"})
	age(t, ws)
	st, s := setup(t, ws, Options{})
	first := snapshot(t, s)
	must(t, os.Remove(filepath.Join(ws, "gone")))
	second := snapshot(t, s)
	if _, ok := contents(t, st, second.Root)["gone"]; ok || second.Root == first.Root {
		t.Fatal("a deleted file is still recorded")
	}
	// The earlier snapshot still has it.
	if got := contents(t, st, first.Root)["gone"]; !strings.HasSuffix(got, " 2") {
		t.Fatalf("first snapshot lost the file: %q", got)
	}
}

func TestSnapshotsOfTheSameContentShareObjects(t *testing.T) {
	files := map[string]string{"a": string(random(5, 300<<10)), "b/c": "same"}
	st, s := setup(t, workspace(t, files), Options{})
	first := snapshot(t, s)
	n := objects(t, st)
	other, err := New(workspace(t, files), st, Options{})
	must(t, err)
	defer other.Close()
	if r := snapshot(t, other); r.Root != first.Root || objects(t, st) != n {
		t.Fatal("identical workspaces were stored twice")
	}
}

func TestACoarseClockGetsTheLongWindow(t *testing.T) {
	defer func(r, f time.Duration) { racyWindow, fineWindow = r, f }(racyWindow, fineWindow)
	racyWindow, fineWindow = 2*time.Second, 50*time.Millisecond
	seen := time.Now().Truncate(time.Second).UnixNano()
	whole := seen - int64(time.Second)    // a ctime in whole seconds
	fine := seen - int64(time.Second) + 7 // with a fraction
	if settled(cached{Key: key{Mtime: whole, Ctime: whole}, Seen: seen}) {
		t.Error("a whole-second ctime one second old was trusted")
	}
	if !settled(cached{Key: key{Mtime: fine, Ctime: fine}, Seen: seen}) {
		t.Error("a fine ctime one second old was not trusted")
	}
}

func TestAnEntryChangedJustBeforeItWasReadIsNotTrusted(t *testing.T) {
	seen := time.Now().UnixNano()
	old := seen - int64(time.Hour)
	recent := seen - int64(time.Millisecond)
	for _, c := range []struct {
		mtime, ctime int64
		want         bool
	}{
		{old, old, true},
		{recent, recent, false},
		{old, recent, false}, // mtime set back after a write
	} {
		if got := settled(cached{Key: key{Mtime: c.mtime, Ctime: c.ctime}, Seen: seen}); got != c.want {
			t.Errorf("mtime %d ctime %d: settled %v", seen-c.mtime, seen-c.ctime, got)
		}
	}
}
