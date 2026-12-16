package restore

import (
	"bytes"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path"
	"strings"
	"sync"
	"testing"

	"github.com/Vasant18/rewind/store"
)

var (
	once   sync.Once
	shared *store.Store
)

func sharedStore(t *testing.T) *store.Store {
	once.Do(func() {
		dir, err := osMkdirTemp()
		if err != nil {
			t.Fatal(err)
		}
		if shared, err = store.Open(dir); err != nil {
			t.Fatal(err)
		}
	})
	return shared
}

// randomTree builds a small tree from seed: nested directories, files,
// links, modes, with names that collide often.
func randomTree(t *testing.T, st *store.Store, seed uint64) store.Hash {
	r := rand.New(rand.NewPCG(seed, 3))
	var build func(depth int) store.Hash
	build = func(depth int) store.Hash {
		var es []store.Entry
		seen := map[string]bool{}
		for range r.IntN(5) {
			name := []string{"a", "b", "c", "d", "e"}[r.IntN(5)]
			if seen[name] {
				continue
			}
			seen[name] = true
			e := store.Entry{Name: name}
			switch k := r.IntN(6); {
			case k <= 2:
				data := []string{"1", "22", "333", "x"}[r.IntN(4)]
				h, err := st.Put([]byte(data))
				if err != nil {
					t.Fatal(err)
				}
				e.Kind, e.Mode, e.Size, e.Chunks = store.File, []fs.FileMode{0o644, 0o755}[r.IntN(2)], int64(len(data)), []store.Hash{h}
			case k <= 4 && depth < 3:
				e.Kind, e.Mode, e.Tree = store.Dir, []fs.FileMode{0o755, 0o700}[r.IntN(2)], build(depth+1)
			default:
				e.Kind, e.Mode, e.Target = store.Link, 0o755, []string{"a", "../b", "c/d"}[r.IntN(3)]
			}
			es = append(es, e)
		}
		h, err := st.PutTree(es)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	return build(0)
}

func flatten(t *testing.T, st *store.Store, root store.Hash) map[string]string {
	out := map[string]string{}
	if err := st.Walk(root, func(p string, e store.Entry) error {
		out[p] = summary(e)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

func summary(e store.Entry) string {
	var b bytes.Buffer
	fmt.Fprintf(&b, "%s %v %d %s", e.Kind, e.Mode, e.Size, e.Target)
	for _, h := range e.Chunks {
		b.WriteString(" " + h.String()[:8])
	}
	return b.String()
}

// apply plays a plan on a model of the workspace, as Apply would on disk.
func apply(t *testing.T, ws map[string]string, pl Plan) {
	for _, a := range pl.Actions {
		switch a.Kind {
		case Remove:
			if _, ok := ws[a.Path]; !ok {
				t.Fatalf("remove %s: not there", a.Path)
			}
			for p := range ws {
				if p == a.Path || strings.HasPrefix(p, a.Path+"/") {
					delete(ws, p)
				}
			}
		case Create, Rewrite:
			if parent := path.Dir(a.Path); parent != "." && !strings.HasPrefix(ws[parent], "dir ") {
				t.Fatalf("%s %s: its directory is not there", a.Kind, a.Path)
			}
			if _, ok := ws[a.Path]; a.Kind == Create && ok {
				t.Fatalf("create %s: already there", a.Path)
			}
			ws[a.Path] = summary(a.Entry)
		}
	}
}

func FuzzPlans(f *testing.F) {
	f.Add(uint64(1), uint64(2), uint64(0))
	f.Add(uint64(7), uint64(7), uint64(5))
	f.Add(uint64(3), uint64(99), uint64(1<<40))
	f.Fuzz(func(t *testing.T, a, b, scope uint64) {
		st := sharedStore(t)
		cur, tgt := randomTree(t, st, a), randomTree(t, st, b)

		// A full plan takes the workspace exactly to the target.
		pl, err := Make(st, cur, tgt, nil)
		if err != nil {
			t.Fatal(err)
		}
		ws := flatten(t, st, cur)
		apply(t, ws, pl)
		want := flatten(t, st, tgt)
		if len(ws) != len(want) {
			t.Fatalf("%d paths after the plan, want %d", len(ws), len(want))
		}
		for p, s := range want {
			if ws[p] != s {
				t.Fatalf("%s: %q, want %q", p, ws[p], s)
			}
		}

		// A scoped plan touches only what the agent changed, and never a
		// path changed both ways unless forced.
		cs, err := st.Diff(cur, tgt)
		if err != nil {
			t.Fatal(err)
		}
		r := rand.New(rand.NewPCG(scope, 9))
		sc := &Scope{Agent: map[string]bool{}, Outside: map[string]bool{}, Force: r.IntN(4) == 0}
		for _, c := range cs {
			switch r.IntN(3) {
			case 0:
				sc.Agent[c.Path] = true
			case 1:
				sc.Outside[c.Path] = true
			default:
				sc.Agent[c.Path], sc.Outside[c.Path] = true, true
			}
		}
		pl, err = Make(st, cur, tgt, sc)
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range pl.Actions {
			if !sc.Agent[x.Path] || (sc.Outside[x.Path] && !sc.Force) {
				t.Fatalf("%s %s is outside the scope", x.Kind, x.Path)
			}
		}
		apply(t, flatten(t, st, cur), pl)
	})
}

func osMkdirTemp() (string, error) { return os.MkdirTemp("", "rewind-fuzz-") }
