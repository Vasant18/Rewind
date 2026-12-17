package store

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const workspaceFile = "workspace"

// Bind ties the store to one workspace, on first use, and refuses any
// other afterwards: a timeline with steps from two workspaces could not be
// restored to either.
func (s *files) Bind(workspace string) error {
	p := filepath.Join(s.dir, workspaceFile)
	b, err := os.ReadFile(p)
	if err == nil {
		if string(b) != workspace {
			return fmt.Errorf("the store %s records %s, not %s", s.dir, b, workspace)
		}
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, []byte(workspace), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, p); err != nil {
		return err
	}
	return syncDir(s.dir)
}

// Workspace is the workspace the store records, or "" before Bind.
func (s *files) Workspace() string {
	b, _ := os.ReadFile(filepath.Join(s.dir, workspaceFile))
	return string(b)
}

const indexDir = "index"

// Index is the stat cache saved under key, or nil if there is none.
func (s *files) Index(key string) ([]byte, error) {
	if err := indexKey(key); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(filepath.Join(s.dir, indexDir, key+".json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return b, err
}

// SetIndex saves the stat cache under key, replacing it whole. It is only
// a cache, so it is renamed into place without a sync: lost, it costs a
// full read of the workspace, never a missed change.
func (s *files) SetIndex(key string, b []byte) error {
	if err := indexKey(key); err != nil {
		return err
	}
	dir := filepath.Join(s.dir, indexDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, key+"-*.tmp")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(b)
	if err := errors.Join(werr, tmp.Close()); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, key+".json"))
}

func indexKey(key string) error {
	if len(key) == 0 || len(key) > 64 || strings.Trim(key, "0123456789abcdef") != "" {
		return fmt.Errorf("index key %q: want up to 64 lowercase hex characters", key)
	}
	return nil
}

const keysFile = "keys"

// Keys is the store's sealed data key, or nil for a store in plaintext.
func (s *files) Keys() ([]byte, error) {
	b, err := os.ReadFile(filepath.Join(s.dir, keysFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return b, err
}

// SetKeys makes the store encrypted. Only an empty store can be: objects or
// records already there were written in plaintext. The keys are linked into
// place, which fails if there are keys already.
func (s *files) SetKeys(b []byte) error {
	if len(s.Records()) > 0 {
		return errors.New("only an empty store can be encrypted: this one has records")
	}
	if shards, _ := os.ReadDir(filepath.Join(s.dir, objectsDir)); len(shards) > 0 {
		return errors.New("only an empty store can be encrypted: this one has objects")
	}
	tmp, err := os.CreateTemp(s.dir, "keys-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, werr := tmp.Write(b)
	if err := errors.Join(werr, tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	if err := os.Link(tmp.Name(), filepath.Join(s.dir, keysFile)); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return errors.New("the store is already encrypted")
		}
		return err
	}
	return syncDir(s.dir)
}
