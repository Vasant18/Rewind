// Package restore puts a workspace back to a recorded tree.
//
// A restore is planned first: the workspace as it is now is compared with
// the target, and each difference becomes an action. A scope can limit the
// plan to paths the agent changed, so edits made outside it meanwhile are
// kept. Applying the plan goes through os.Root: nothing it writes can land
// outside the workspace, whatever the recorded trees say.
package restore

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/Vasant18/rewind/store"
)

// Kind is what an action does.
type Kind string

const (
	Create  Kind = "create"  // the path is in the target, not in the workspace
	Rewrite Kind = "rewrite" // it is in both, with other content or mode
	Remove  Kind = "remove"  // it is in the workspace, not in the target
)

// Action is one step of a plan. Entry is what the path becomes, or for
// Remove what is there now.
type Action struct {
	Kind  Kind
	Path  string
	Entry store.Entry
}

// Skip is a difference the plan leaves alone, and why.
type Skip struct {
	Path, Why string
}

// Plan is what a restore will do.
type Plan struct {
	Current, Target store.Hash
	Actions         []Action
	// Conflicts are paths the agent changed that were also changed outside
	// it: restoring them would undo someone else's work.
	Conflicts []Skip
	// Kept are paths changed only outside the agent, left as they are.
	Kept []Skip
}

// Scope limits a plan to paths agent steps changed. Without one, a plan
// restores every path.
type Scope struct {
	Agent   map[string]bool // changed by agent steps since the target
	Outside map[string]bool // changed by drift or restores since the target
	// Force restores conflicts too.
	Force bool
}

func (s *Scope) decide(p string) (ok bool, skip *Skip, conflict bool) {
	if s == nil {
		return true, nil, false
	}
	switch {
	case s.Agent[p] && s.Outside[p] && !s.Force:
		return false, &Skip{p, "changed by the agent and outside it"}, true
	case s.Agent[p]:
		return true, nil, false
	case s.Outside[p]:
		return false, &Skip{p, "changed outside the agent"}, false
	}
	return false, &Skip{p, "no record since the target changed it"}, false
}

// Make plans going from the tree current to the tree target.
func Make(st *store.Store, current, target store.Hash, scope *Scope) (Plan, error) {
	pl := Plan{Current: current, Target: target}
	cs, err := st.Diff(current, target)
	if err != nil {
		return pl, err
	}
	absent := map[string]bool{} // not in the workspace now
	for _, c := range cs {
		if c.Op == store.Added {
			absent[c.Path] = true
		}
	}
	selected := map[string]bool{}
	for _, c := range cs {
		ok, skip, conflict := scope.decide(c.Path)
		switch {
		case ok:
			selected[c.Path] = true
		case conflict:
			pl.Conflicts = append(pl.Conflicts, *skip)
		default:
			pl.Kept = append(pl.Kept, *skip)
		}
	}

	removed := map[string]bool{} // gone, with all that was in it
	created := map[string]bool{} // directories this plan makes
	kept := map[string]bool{}    // directories that stay because of what is in them
	gone := func(p string) bool {
		for q := p; q != "."; q = path.Dir(q) {
			if removed[q] {
				return true
			}
		}
		return false
	}
	for _, c := range cs {
		// An added path may sit where something was just removed: a link
		// that becomes a directory again. Its parent is checked below.
		if !selected[c.Path] || (c.Op != store.Added && gone(c.Path)) {
			continue
		}
		switch c.Op {
		case store.Deleted:
			// A directory goes whole only if everything in it goes too;
			// otherwise what is kept keeps it, and its contents go one by one.
			if c.Old.Kind == store.Dir && !allSelected(cs, c.Path, selected) {
				pl.Kept = append(pl.Kept, Skip{c.Path, "a directory holding paths the restore keeps"})
				kept[c.Path] = true
				continue
			}
			pl.Actions = append(pl.Actions, Action{Remove, c.Path, c.Old})
			removed[c.Path] = true
		case store.Added:
			if kept[c.Path] {
				pl.Conflicts = append(pl.Conflicts, Skip{c.Path, "a directory the restore keeps is in the way"})
				continue
			}
			parent := path.Dir(c.Path)
			if parent != "." && !created[parent] && (absent[parent] || gone(parent)) {
				pl.Conflicts = append(pl.Conflicts, Skip{c.Path, "its directory is not there and the restore does not make it"})
				continue
			}
			pl.Actions = append(pl.Actions, Action{Create, c.Path, c.New})
			if c.New.Kind == store.Dir {
				created[c.Path] = true
			}
		case store.Modified:
			pl.Actions = append(pl.Actions, Action{Rewrite, c.Path, c.New})
		}
	}
	return pl, nil
}

func allSelected(cs []store.Change, dir string, selected map[string]bool) bool {
	prefix := dir + "/"
	for _, c := range cs {
		if strings.HasPrefix(c.Path, prefix) && !selected[c.Path] {
			return false
		}
	}
	return true
}

// Apply carries out the plan in the workspace. It stops at the first
// error; the workspace is then part restored, and running the same restore
// again finishes it.
func Apply(ws *os.Root, st *store.Store, pl Plan) error {
	var modes []Action // directory modes, set last so a read-only directory can still be filled
	for _, a := range pl.Actions {
		var err error
		switch {
		case a.Kind == Remove:
			err = ws.RemoveAll(a.Path)
		case a.Entry.Kind == store.Dir:
			if a.Kind == Create {
				err = ws.Mkdir(a.Path, 0o700)
			}
			modes = append(modes, a)
		case a.Entry.Kind == store.File:
			err = writeFile(ws, st, a.Path, a.Entry)
		case a.Entry.Kind == store.Link:
			err = link(ws, a.Path, a.Entry.Target)
		}
		if err != nil {
			return fmt.Errorf("%s %s: %w", a.Kind, a.Path, err)
		}
	}
	slices.Reverse(modes) // deepest first
	for _, a := range modes {
		if err := ws.Chmod(a.Path, a.Entry.Mode); err != nil {
			return fmt.Errorf("mode of %s: %w", a.Path, err)
		}
	}
	return nil
}

// writeFile writes beside the path and renames over it, so a failed
// restore never leaves half a file. The temp name is random and opened
// O_EXCL, so a planted symlink cannot catch the write.
func writeFile(ws *os.Root, st *store.Store, p string, e store.Entry) error {
	tmp := fmt.Sprintf("%s.rewind-%s.tmp", p, rand.Text()[:12])
	f, err := ws.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = st.Copy(f, e.Chunks)
	if err == nil {
		err = f.Chmod(e.Mode)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = ws.Rename(tmp, p)
	}
	if err != nil {
		ws.Remove(tmp)
	}
	return err
}

func link(ws *os.Root, p, target string) error {
	if err := ws.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return ws.Symlink(target, p)
}
