package store

import (
	"path"
	"slices"
	"strings"
)

// Op is how a path changed between two trees.
type Op string

const (
	Added    Op = "added"
	Deleted  Op = "deleted"
	Modified Op = "modified"
)

// Change is one path that differs between two trees. A path that changed
// kind, such as a file replaced by a directory, is deleted and then added.
type Change struct {
	Path     string
	Op       Op
	Old, New Entry // the zero Entry when the path is not in that tree
}

// Counts sums changes by kind.
type Counts struct {
	Added    int `json:"added,omitempty"`
	Deleted  int `json:"deleted,omitempty"`
	Modified int `json:"modified,omitempty"`
}

// Count sums changes.
func Count(cs []Change) Counts {
	var c Counts
	for _, ch := range cs {
		switch ch.Op {
		case Added:
			c.Added++
		case Deleted:
			c.Deleted++
		case Modified:
			c.Modified++
		}
	}
	return c
}

// Diff lists what changed from tree a to tree b, in path order. Everything
// inside an added or deleted directory is listed too. Subtrees with the
// same hash are not read: an edit to one file reads only the trees on its
// path.
func (s *Store) Diff(a, b Hash) ([]Change, error) {
	var out []Change
	err := s.diff(a, b, "", &out)
	return out, err
}

func (s *Store) entries(h Hash) ([]Entry, error) {
	if h.IsZero() {
		return nil, nil
	}
	return s.GetTree(h)
}

func (s *Store) diff(a, b Hash, dir string, out *[]Change) error {
	if a == b {
		return nil
	}
	ea, err := s.entries(a)
	if err != nil {
		return err
	}
	eb, err := s.entries(b)
	if err != nil {
		return err
	}
	for i, j := 0, 0; i < len(ea) || j < len(eb); {
		var c int
		switch {
		case i == len(ea):
			c = 1
		case j == len(eb):
			c = -1
		default:
			c = strings.Compare(ea[i].Name, eb[j].Name)
		}
		switch {
		case c < 0:
			if err := s.all(Deleted, ea[i], dir, out); err != nil {
				return err
			}
			i++
		case c > 0:
			if err := s.all(Added, eb[j], dir, out); err != nil {
				return err
			}
			j++
		default:
			if err := s.both(ea[i], eb[j], dir, out); err != nil {
				return err
			}
			i, j = i+1, j+1
		}
	}
	return nil
}

func (s *Store) both(old, new Entry, dir string, out *[]Change) error {
	p := path.Join(dir, old.Name)
	if old.Kind != new.Kind {
		if err := s.all(Deleted, old, dir, out); err != nil {
			return err
		}
		return s.all(Added, new, dir, out)
	}
	if old.Kind == Dir {
		if old.Mode != new.Mode {
			*out = append(*out, Change{Path: p, Op: Modified, Old: old, New: new})
		}
		return s.diff(old.Tree, new.Tree, p, out)
	}
	if old.Mode != new.Mode || old.Size != new.Size || old.Target != new.Target || !slices.Equal(old.Chunks, new.Chunks) {
		*out = append(*out, Change{Path: p, Op: Modified, Old: old, New: new})
	}
	return nil
}

// all lists e, and everything under it if it is a directory, as op.
func (s *Store) all(op Op, e Entry, dir string, out *[]Change) error {
	p := path.Join(dir, e.Name)
	ch := Change{Path: p, Op: op}
	if op == Added {
		ch.New = e
	} else {
		ch.Old = e
	}
	*out = append(*out, ch)
	if e.Kind != Dir {
		return nil
	}
	return s.walk(e.Tree, p, func(q string, sub Entry) error {
		ch := Change{Path: q, Op: op}
		if op == Added {
			ch.New = sub
		} else {
			ch.Old = sub
		}
		*out = append(*out, ch)
		return nil
	})
}

// Lookup finds the entry at a slash-separated path under root.
func (s *Store) Lookup(root Hash, p string) (Entry, bool, error) {
	h := root
	parts := strings.Split(path.Clean(p), "/")
	for i, name := range parts {
		es, err := s.GetTree(h)
		if err != nil {
			return Entry{}, false, err
		}
		k, found := slices.BinarySearchFunc(es, name, func(e Entry, n string) int { return strings.Compare(e.Name, n) })
		if !found {
			return Entry{}, false, nil
		}
		e := es[k]
		if i == len(parts)-1 {
			return e, true, nil
		}
		if e.Kind != Dir {
			return Entry{}, false, nil
		}
		h = e.Tree
	}
	return Entry{}, false, nil
}
