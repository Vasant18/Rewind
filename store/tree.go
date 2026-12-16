package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"
	"unicode/utf8"
)

// Kind is what an entry is.
type Kind string

const (
	File Kind = "file"
	Dir  Kind = "dir"
	Link Kind = "link"
)

// Entry is one name in a directory.
type Entry struct {
	Name string      `json:"name"`
	Kind Kind        `json:"kind"`
	Mode fs.FileMode `json:"mode"` // permission bits only
	// Files: their size and chunks, in order. An empty file has none.
	Size   int64  `json:"size,omitempty"`
	Chunks []Hash `json:"chunks,omitempty"`
	// Directories: the tree of what is in them.
	Tree Hash `json:"tree,omitzero"`
	// Symbolic links: where they point, never followed.
	Target string `json:"target,omitempty"`
}

var treeHeader = []byte("rewind tree 1\n")

// A restore writes these names to disk, so a tree from a damaged or forged
// store must not be able to name anything outside its own directory.
func (e Entry) check() error {
	switch {
	case e.Name == "" || e.Name == "." || e.Name == "..":
		return fmt.Errorf("entry name %q", e.Name)
	case strings.ContainsAny(e.Name, "/\x00"):
		return fmt.Errorf("entry name %q has a slash or NUL", e.Name)
	case !utf8.ValidString(e.Name):
		return fmt.Errorf("entry name %q is not UTF-8", e.Name)
	case e.Mode&^fs.ModePerm != 0:
		return fmt.Errorf("entry %q: mode %v has more than permission bits", e.Name, e.Mode)
	}
	switch e.Kind {
	case File:
		if e.Size < 0 || !e.Tree.IsZero() || e.Target != "" {
			return fmt.Errorf("file %q has fields of another kind", e.Name)
		}
		if (e.Size == 0) != (len(e.Chunks) == 0) {
			return fmt.Errorf("file %q: size %d with %d chunks", e.Name, e.Size, len(e.Chunks))
		}
	case Dir:
		if e.Tree.IsZero() || e.Size != 0 || len(e.Chunks) != 0 || e.Target != "" {
			return fmt.Errorf("directory %q must have a tree and nothing else", e.Name)
		}
	case Link:
		if e.Target == "" || strings.ContainsRune(e.Target, 0) || !utf8.ValidString(e.Target) ||
			e.Size != 0 || len(e.Chunks) != 0 || !e.Tree.IsZero() {
			return fmt.Errorf("link %q is malformed", e.Name)
		}
	default:
		return fmt.Errorf("entry %q has kind %q", e.Name, e.Kind)
	}
	return nil
}

// EncodeTree is the stored form of a directory: the entries sorted by name.
func EncodeTree(entries []Entry) ([]byte, error) {
	es := slices.Clone(entries)
	slices.SortFunc(es, func(a, b Entry) int { return strings.Compare(a.Name, b.Name) })
	if err := checkEntries(es); err != nil {
		return nil, err
	}
	if es == nil {
		es = []Entry{}
	}
	body, err := json.Marshal(es)
	if err != nil {
		return nil, err
	}
	return append(slices.Clone(treeHeader), body...), nil
}

// DecodeTree reads a stored tree and checks every entry.
func DecodeTree(b []byte) ([]Entry, error) {
	body, ok := bytes.CutPrefix(b, treeHeader)
	if !ok {
		return nil, errors.New("not a tree")
	}
	var es []Entry
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&es); err != nil {
		return nil, fmt.Errorf("tree: %w", err)
	}
	if dec.More() {
		return nil, errors.New("tree: data after the entries")
	}
	return es, checkEntries(es)
}

func checkEntries(es []Entry) error {
	for i, e := range es {
		if err := e.check(); err != nil {
			return err
		}
		if i > 0 && es[i-1].Name >= e.Name {
			return fmt.Errorf("tree: %q and %q are out of order or repeated", es[i-1].Name, e.Name)
		}
	}
	return nil
}

// PutTree stores a directory.
func (s *Store) PutTree(entries []Entry) (Hash, error) {
	b, err := EncodeTree(entries)
	if err != nil {
		return Hash{}, err
	}
	return s.Put(b)
}

// GetTree reads a directory.
func (s *Store) GetTree(h Hash) ([]Entry, error) {
	b, err := s.Get(h)
	if err != nil {
		return nil, err
	}
	return DecodeTree(b)
}

// Walk calls fn for every entry under root, depth first in name order,
// with the entry's slash-separated path. A directory comes before what is
// in it.
func (s *Store) Walk(root Hash, fn func(p string, e Entry) error) error {
	return s.walk(root, "", fn)
}

func (s *Store) walk(h Hash, dir string, fn func(string, Entry) error) error {
	es, err := s.GetTree(h)
	if err != nil {
		return err
	}
	for _, e := range es {
		p := path.Join(dir, e.Name)
		if err := fn(p, e); err != nil {
			return err
		}
		if e.Kind == Dir {
			if err := s.walk(e.Tree, p, fn); err != nil {
				return err
			}
		}
	}
	return nil
}
