package store

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

const workspaceFile = "workspace"

// Bind ties the store to one workspace, on first use, and refuses any
// other afterwards: a timeline with steps from two workspaces could not be
// restored to either.
func (s *Store) Bind(workspace string) error {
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
func (s *Store) Workspace() string {
	b, _ := os.ReadFile(filepath.Join(s.dir, workspaceFile))
	return string(b)
}
