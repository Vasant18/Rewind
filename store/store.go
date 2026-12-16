// Package store keeps Rewind's record: file chunks, directory trees and the
// timeline, in a directory the agent cannot reach.
//
// Objects are named by their SHA-256 and never change once written. Each
// is written to a temp file, fsynced, made read-only and hard-linked into
// place, which fails rather than replace an existing name. The timeline is
// written last, after a full sync, so a crash leaves at most a temp file or
// an object nothing refers to, never a timeline record pointing at
// something missing.
package store

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

const (
	objectsDir   = "objects"
	tmpDir       = "tmp"
	timelineFile = "timeline"
	lockFile     = "lock"
)

// Store is an open store. One process at a time may hold it.
type Store struct {
	dir  string
	lock *os.File
	tl   *timeline
}

// CorruptError means an object's bytes no longer hash to its name.
type CorruptError struct{ Hash Hash }

func (e *CorruptError) Error() string { return "object " + e.Hash.String() + " is damaged" }

// failpoint lets tests stop a write part way, as a crash would.
var failpoint func(op string) error

func fail(op string) error {
	if failpoint == nil {
		return nil
	}
	return failpoint(op)
}

// Open opens the store in dir, creating it if needed, and takes its lock.
func Open(dir string) (*Store, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	for _, d := range []string{abs, filepath.Join(abs, objectsDir), filepath.Join(abs, tmpDir)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	lf, err := os.OpenFile(filepath.Join(abs, lockFile), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := lock(lf); err != nil {
		lf.Close()
		return nil, fmt.Errorf("store %s is in use by another process: %w", abs, err)
	}
	if err := syncDir(abs); err != nil {
		lf.Close()
		return nil, err
	}
	tl, err := openTimeline(filepath.Join(abs, timelineFile))
	if err != nil {
		lf.Close()
		return nil, fmt.Errorf("store %s: %w", abs, err)
	}
	return &Store{dir: abs, lock: lf, tl: tl}, nil
}

// Dir is the store's absolute path.
func (s *Store) Dir() string { return s.dir }

// Close releases the timeline and the lock.
func (s *Store) Close() error {
	return errors.Join(s.tl.close(), s.lock.Close())
}

func objectPath(dir string, h Hash) string {
	x := h.String()
	return filepath.Join(dir, objectsDir, x[:2], x[2:])
}

// Has reports whether the object is in the store. It does not check the
// object's bytes; Get and Verify do.
func (s *Store) Has(h Hash) bool {
	_, err := os.Lstat(objectPath(s.dir, h))
	return err == nil
}

// Put stores data and returns its hash. Storing the same bytes twice keeps
// one copy.
func (s *Store) Put(data []byte) (Hash, error) {
	h := Sum(data)
	p := objectPath(s.dir, h)
	if _, err := os.Lstat(p); err == nil {
		return h, nil
	}
	shard := filepath.Dir(p)
	if _, err := os.Lstat(shard); errors.Is(err, fs.ErrNotExist) {
		if err := os.Mkdir(shard, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return h, err
		}
		if err := fsyncDir(filepath.Dir(shard)); err != nil {
			return h, err
		}
	}
	tmp, err := s.writeTemp(data)
	if err != nil {
		return h, err
	}
	defer os.Remove(tmp)
	if err := fail("object.link"); err != nil {
		return h, err
	}
	if err := os.Link(tmp, p); err != nil && !errors.Is(err, fs.ErrExist) {
		return h, err
	}
	if err := fail("object.syncdir"); err != nil {
		return h, err
	}
	return h, fsyncDir(shard)
}

func (s *Store) writeTemp(data []byte) (string, error) {
	f, err := os.CreateTemp(filepath.Join(s.dir, tmpDir), "obj-*")
	if err != nil {
		return "", err
	}
	name := f.Name()
	err = func() error {
		if err := fail("object.write"); err != nil {
			f.Write(data[:len(data)/2])
			return err
		}
		if _, err := f.Write(data); err != nil {
			return err
		}
		if err := fail("object.sync"); err != nil {
			return err
		}
		if err := fsync(f); err != nil {
			return err
		}
		return f.Chmod(0o444)
	}()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(name)
		return "", err
	}
	return name, nil
}

// Size is an object's length, without reading it.
func (s *Store) Size(h Hash) (int64, error) {
	info, err := os.Stat(objectPath(s.dir, h))
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// Get returns an object's bytes, checked against its name.
func (s *Store) Get(h Hash) ([]byte, error) { return get(s.dir, h) }

func get(dir string, h Hash) ([]byte, error) {
	b, err := os.ReadFile(objectPath(dir, h))
	if err != nil {
		return nil, err
	}
	if Sum(b) != h {
		return nil, &CorruptError{h}
	}
	return b, nil
}

// PutFile splits r into chunks and stores them.
func (s *Store) PutFile(r io.Reader) (chunks []Hash, size int64, err error) {
	err = Split(r, func(c []byte) error {
		h, err := s.Put(c)
		if err != nil {
			return err
		}
		chunks = append(chunks, h)
		size += int64(len(c))
		return nil
	})
	return chunks, size, err
}

// Copy writes the file made of chunks to w.
func (s *Store) Copy(w io.Writer, chunks []Hash) (int64, error) {
	var n int64
	for _, h := range chunks {
		b, err := s.Get(h)
		if err != nil {
			return n, err
		}
		m, err := io.Copy(w, bytes.NewReader(b))
		n += m
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func fsyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return fsync(d)
}
