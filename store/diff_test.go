package store

import (
	"io/fs"
	"os"
	"strings"
	"testing"
)

// tree builds nested trees from paths. A path ending in "/" is an empty
// directory, "name -> target" a link, "name !x" an executable file.
func tree(t *testing.T, s *Store, files map[string]string) Hash {
	t.Helper()
	type dir struct {
		files map[string]Entry
		dirs  map[string]*dir
	}
	newDir := func() *dir { return &dir{files: map[string]Entry{}, dirs: map[string]*dir{}} }
	root := newDir()
	for p, data := range files {
		parts := strings.Split(strings.TrimSuffix(p, "/"), "/")
		d := root
		for _, name := range parts[:len(parts)-1] {
			if d.dirs[name] == nil {
				d.dirs[name] = newDir()
			}
			d = d.dirs[name]
		}
		name := parts[len(parts)-1]
		switch {
		case strings.HasSuffix(p, "/"):
			if d.dirs[name] == nil {
				d.dirs[name] = newDir()
			}
		case strings.HasPrefix(data, "-> "):
			d.files[name] = Entry{Name: name, Kind: Link, Mode: 0o777, Target: data[3:]}
		default:
			mode := fs.FileMode(0o644)
			if strings.HasSuffix(data, " !x") {
				mode = 0o755
			}
			e := Entry{Name: name, Kind: File, Mode: mode}
			if data != "" {
				e.Size, e.Chunks = int64(len(data)), []Hash{mustPut(t, s, data)}
			}
			d.files[name] = e
		}
	}
	var put func(*dir) Hash
	put = func(d *dir) Hash {
		var es []Entry
		for _, e := range d.files {
			es = append(es, e)
		}
		for name, sub := range d.dirs {
			es = append(es, Entry{Name: name, Kind: Dir, Mode: 0o755, Tree: put(sub)})
		}
		h, err := s.PutTree(es)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	return put(root)
}

func changes(t *testing.T, s *Store, a, b Hash) string {
	t.Helper()
	cs, err := s.Diff(a, b)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, c := range cs {
		out = append(out, string(c.Op)+" "+c.Path)
	}
	return strings.Join(out, ", ")
}

func TestDiffListsEveryChangedPath(t *testing.T) {
	s := open(t, t.TempDir())
	a := tree(t, s, map[string]string{
		"README":       "hi",
		"src/a.go":     "a",
		"src/b.go":     "b",
		"old/x":        "x",
		"old/deep/y":   "y",
		"run.sh":       "echo",
		"link":         "-> README",
		"becomes-dir":  "file",
		"same/deep/z":  "z",
		"empty-later/": "",
	})
	b := tree(t, s, map[string]string{
		"README":        "hello",
		"src/a.go":      "a",
		"src/c.go":      "c",
		"run.sh":        "echo !x",
		"link":          "-> src/a.go",
		"becomes-dir/f": "f",
		"same/deep/z":   "z",
		"new/":          "",
		"empty-later/":  "",
	})
	want := "modified README, " +
		"deleted becomes-dir, added becomes-dir, added becomes-dir/f, " +
		"modified link, added new, " +
		"deleted old, deleted old/deep, deleted old/deep/y, deleted old/x, " +
		"modified run.sh, deleted src/b.go, added src/c.go"
	if got := changes(t, s, a, b); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	if got := changes(t, s, a, a); got != "" {
		t.Fatalf("a tree differs from itself: %s", got)
	}
	cs, _ := s.Diff(a, b)
	if c := Count(cs); c != (Counts{Added: 4, Deleted: 6, Modified: 3}) {
		t.Fatalf("counts %+v", c)
	}
}

func TestDiffFromNothingAddsEverything(t *testing.T) {
	s := open(t, t.TempDir())
	b := tree(t, s, map[string]string{"a": "1", "d/e": "2"})
	if got := changes(t, s, Hash{}, b); got != "added a, added d, added d/e" {
		t.Fatal(got)
	}
	if got := changes(t, s, b, Hash{}); got != "deleted a, deleted d, deleted d/e" {
		t.Fatal(got)
	}
}

func TestDiffDoesNotReadUnchangedSubtrees(t *testing.T) {
	s := open(t, t.TempDir())
	a := tree(t, s, map[string]string{"f": "1", "big/x": "x"})
	b := tree(t, s, map[string]string{"f": "2", "big/x": "x"})
	big, _, _ := s.Lookup(a, "big")
	// With the shared subtree gone, Diff still works: it never reads it.
	if err := removeObject(s, big.Tree); err != nil {
		t.Fatal(err)
	}
	if got := changes(t, s, a, b); got != "modified f" {
		t.Fatal(got)
	}
}

func removeObject(s *Store, h Hash) error { return os.Remove(objectPath(s.Dir(), h)) }

func TestLookupFindsPaths(t *testing.T) {
	s := open(t, t.TempDir())
	root := tree(t, s, map[string]string{"a/b/c.txt": "c", "top": "t"})
	for p, found := range map[string]bool{"a/b/c.txt": true, "a/b": true, "top": true, "a/x": false, "top/x": false, "nope": false} {
		e, ok, err := s.Lookup(root, p)
		if err != nil || ok != found {
			t.Errorf("%s: found %v, %v", p, ok, err)
		}
		if ok && !strings.HasSuffix(p, e.Name) {
			t.Errorf("%s: got %s", p, e.Name)
		}
	}
}

func TestAStoreRecordsOneWorkspace(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	if err := s.Bind("/work/a"); err != nil {
		t.Fatal(err)
	}
	if err := s.Bind("/work/a"); err != nil {
		t.Fatalf("binding again: %v", err)
	}
	if err := s.Bind("/work/b"); err == nil || !strings.Contains(err.Error(), "records /work/a") {
		t.Fatalf("bound a second workspace: %v", err)
	}
	s.Close()
	if s := open(t, dir); s.Workspace() != "/work/a" {
		t.Fatalf("workspace %q after reopening", s.Workspace())
	}
}
