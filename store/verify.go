package store

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// Report is what Verify found.
type Report struct {
	Objects int
	Records int
	Head    Hash // vouches for the whole chain; keep a copy somewhere else
	// Problems mean the record cannot be trusted: damaged or missing
	// objects, or an edited timeline.
	Problems []string
	// Notes are leftovers of interrupted writes, harmless to the record.
	Notes []string
}

// OK reports whether Verify found no problems.
func (r Report) OK() bool { return len(r.Problems) == 0 }

func (r *Report) problem(format string, a ...any) {
	r.Problems = append(r.Problems, fmt.Sprintf(format, a...))
}

func (r *Report) note(format string, a ...any) {
	r.Notes = append(r.Notes, fmt.Sprintf(format, a...))
}

// Verify checks the store in dir without taking its lock or changing it:
// every object must hash to its name, the timeline's chain must be whole,
// and everything a record refers to must be there and intact. An encrypted
// store's objects cannot be opened without its key, so here they are only
// checked for presence; Store.Verify, unlocked, opens them.
func Verify(dir string) (Report, error) {
	var r Report
	_, err := os.Stat(filepath.Join(dir, keysFile))
	sealed := err == nil
	damaged, sizes := map[Hash]bool{}, map[Hash]int64{}
	if err := verifyObjects(dir, &r, damaged, sizes, sealed); err != nil {
		return r, err
	}
	if tmp, err := os.ReadDir(filepath.Join(dir, tmpDir)); err == nil && len(tmp) > 0 {
		r.note("%d temp files left by interrupted writes", len(tmp))
	}

	f, err := os.Open(filepath.Join(dir, timelineFile))
	if errors.Is(err, fs.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return r, err
	}
	defer f.Close()
	t, err := readTimeline(f)
	if err != nil {
		r.problem("timeline: %v", err)
	}
	if t.torn {
		r.note("the last timeline line was cut short by a crash; the next open drops it")
	}
	r.Records = len(t.records)
	if n := len(t.hashes); n > 0 {
		r.Head = t.hashes[n-1]
	}
	if sealed {
		r.note("encrypted: records and objects were checked for presence only; verify with the key to open and check them")
	}
	w := reach{dir: dir, r: &r, damaged: damaged, seen: map[Hash]bool{}, sizes: sizes}
	for _, e := range t.records {
		what := fmt.Sprintf("record %d", e.Seq)
		for _, h := range []Hash{e.Before, e.After} {
			switch {
			case h.IsZero():
			case sealed:
				w.chunk(h, what) // present; what it holds needs the key
			default:
				w.tree(h, what)
			}
		}
		if !e.Input.IsZero() {
			w.chunk(e.Input, what)
		}
		if e.Undoes != 0 && t.records[e.Undoes-1].Kind != Step {
			r.problem("%s undoes record %d, which is a %s, not a step", what, e.Undoes, t.records[e.Undoes-1].Kind)
		}
	}
	return r, nil
}

func verifyObjects(dir string, r *Report, damaged map[Hash]bool, sizes map[Hash]int64, sealed bool) error {
	root := filepath.Join(dir, objectsDir)
	shards, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, sh := range shards {
		if _, err := hex.DecodeString(sh.Name()); err != nil || len(sh.Name()) != 2 || !sh.IsDir() {
			r.problem("objects/%s does not belong in the store", sh.Name())
			continue
		}
		names, err := os.ReadDir(filepath.Join(root, sh.Name()))
		if err != nil {
			r.problem("objects/%s: %v", sh.Name(), err)
			continue
		}
		for _, n := range names {
			rel := sh.Name() + "/" + n.Name()
			h, err := ParseHash(sh.Name() + n.Name())
			if err != nil || !n.Type().IsRegular() {
				r.problem("objects/%s does not belong in the store", rel)
				continue
			}
			r.Objects++
			if sealed {
				if info, err := n.Info(); err == nil {
					sizes[h] = info.Size()
				}
			} else if b, err := get(dir, h); err != nil {
				damaged[h] = true
				r.problem("objects/%s: %v", rel, err)
			} else {
				sizes[h] = int64(len(b))
			}
			if info, err := n.Info(); err == nil && info.Mode().Perm()&0o222 != 0 {
				r.note("objects/%s is writable; objects are written read-only", rel)
			}
		}
	}
	return nil
}

// reach walks what timeline records refer to, once per tree.
type reach struct {
	dir     string
	r       *Report
	damaged map[Hash]bool
	seen    map[Hash]bool
	sizes   map[Hash]int64 // every intact object
}

func (w *reach) object(h Hash, what string) ([]byte, bool) {
	if w.damaged[h] {
		return nil, false // already reported
	}
	b, err := get(w.dir, h)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		w.r.problem("%s: %s is missing", what, h)
		w.damaged[h] = true
		return nil, false
	case err != nil:
		w.r.problem("%s: %v", what, err)
		w.damaged[h] = true
		return nil, false
	}
	return b, true
}

// chunk returns a chunk's length, known from the pass over every object.
func (w *reach) chunk(h Hash, what string) (int64, bool) {
	if n, ok := w.sizes[h]; ok {
		return n, true
	}
	if !w.damaged[h] {
		w.r.problem("%s: %s is missing", what, h)
		w.damaged[h] = true
	}
	return 0, false
}

func (w *reach) tree(h Hash, what string) {
	if w.seen[h] {
		return
	}
	w.seen[h] = true
	b, ok := w.object(h, what)
	if !ok {
		return
	}
	es, err := DecodeTree(b)
	if err != nil {
		w.r.problem("%s: tree %s: %v", what, h, err)
		return
	}
	for _, e := range es {
		switch e.Kind {
		case Dir:
			w.tree(e.Tree, what)
		case File:
			var size int64
			whole := true
			for _, c := range e.Chunks {
				n, ok := w.chunk(c, what)
				whole = whole && ok
				size += n
			}
			if whole && size != e.Size {
				w.r.problem("%s: file %q is %d bytes in its tree but its chunks hold %d", what, e.Name, e.Size, size)
			}
		}
	}
}
