package rewind

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Vasant18/rewind/store"
)

// An encrypted store survives a restart like any other: unlocked, its
// timeline, its pause and its restores all come back.
func TestAnEncryptedRecordSurvivesARestart(t *testing.T) {
	ws := workspace(t, manyFiles(30))
	dir := filepath.Join(t.TempDir(), "store")
	k, err := store.NewKey()
	must(t, err)
	st, err := store.Open(dir)
	must(t, err)
	must(t, st.Encrypt(k.PublicKey()))
	rec, err := New(ws, st, Options{Detect: defaults()})
	must(t, err)
	before := state(t, ws)
	must(t, try(rec, "wipe", deleteSrc(t, ws))) // pauses
	rec.Close()
	st.Close()

	st, err = store.Open(dir)
	must(t, err)
	defer st.Close()
	// Locked, it cannot record: nothing would be readable later.
	if _, err := New(ws, st, Options{Detect: defaults()}); !errors.Is(err, store.ErrLocked) {
		t.Fatalf("recording on a locked store: %v", err)
	}
	must(t, st.Unlock(k))
	rec, err = New(ws, st, Options{Detect: defaults()})
	must(t, err)
	defer rec.Close()
	if alarms, _ := rec.Halted(); len(alarms) != 1 || alarms[0].Rule != "delete" {
		t.Fatalf("the pause did not survive: %+v", alarms)
	}
	restoreTo(t, rec, Before(2), RestoreOptions{})
	same(t, "after restoring an encrypted record", state(t, ws), before)
	raw, _ := os.ReadFile(filepath.Join(dir, "timeline"))
	if strings.Contains(string(raw), "wipe") || strings.Contains(string(raw), "delete") {
		t.Fatal("the timeline shows what the agent did")
	}
}
