package rewind

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Vasant18/rewind/store"
)

func TestCheckSaysWhetherARunIsHalted(t *testing.T) {
	ws := workspace(t, manyFiles(30))
	st := openStore(t)
	rec := recorder(t, ws, st, Options{Detect: defaults()})

	c, err := Check(st)
	must(t, err)
	if len(c.Halted) != 0 || c.Stopped || c.Records != 1 {
		t.Fatalf("a fresh store: %+v", c)
	}

	must(t, try(rec, "wipe", deleteSrc(t, ws)))
	c, err = Check(st)
	must(t, err)
	rs := st.Records()
	if len(c.Halted) != 1 || c.Halted[0].Rule != "delete" || c.Halted[0].Act != store.Pause ||
		c.Halted[0].Seq != rs[len(rs)-1].Seq || c.Stopped || c.Records != len(rs) {
		t.Fatalf("after a pausing alarm: %+v (the last record is %d)", c, rs[len(rs)-1].Seq)
	}

	// A restore does not lift a pause; a resume does.
	restoreTo(t, rec, Before(2), RestoreOptions{})
	if c, err = Check(st); err != nil || len(c.Halted) != 1 {
		t.Fatalf("after a restore: %+v, %v", c, err)
	}
	must(t, rec.Resume("looked at it"))
	if c, err = Check(st); err != nil || len(c.Halted) != 0 {
		t.Fatalf("after a resume: %+v, %v", c, err)
	}
}

func TestCheckSeesAStopAndAnAlarmAfterAResume(t *testing.T) {
	src := map[string]string{}
	for i := range 4 {
		src[fmt.Sprintf("doc%d.md", i)] = strings.Repeat("Plain text, the kind people keep. ", 40)
	}
	ws := workspace(t, src)
	st := openStore(t)
	rec := recorder(t, ws, st, Options{Detect: defaults()})
	encrypt := func() {
		for name := range src {
			junk := make([]byte, 1500)
			rand.Read(junk)
			must(t, os.WriteFile(filepath.Join(ws, name), junk, 0o644))
		}
	}
	must(t, try(rec, "encrypt", encrypt))
	c, err := Check(st)
	must(t, err)
	if !c.Stopped || len(c.Halted) == 0 || c.Halted[0].Act != store.Stop {
		t.Fatalf("a stop: %+v", c)
	}
	must(t, rec.Resume("restored"))
	if c, err = Check(st); err != nil || len(c.Halted) != 0 || c.Stopped {
		t.Fatalf("after the resume: %+v, %v", c, err)
	}
	// An alarm that comes after the resume is not hidden by it.
	restoreTo(t, rec, Before(2), RestoreOptions{})
	must(t, try(rec, "encrypt", encrypt))
	if c, err = Check(st); err != nil || !c.Stopped {
		t.Fatalf("an alarm after a resume: %+v, %v", c, err)
	}
}

func TestCheckRefusesWhatItCannotSeeInto(t *testing.T) {
	// A store with no records says nothing: it is not "fine".
	if _, err := Check(openStore(t)); !errors.Is(err, ErrNoRecords) {
		t.Fatalf("an empty store: %v", err)
	}

	// An encrypted store opened without its key hides its alarms.
	ws := workspace(t, manyFiles(30))
	dir := filepath.Join(t.TempDir(), "store")
	k, err := store.NewKey()
	must(t, err)
	st, err := store.Open(dir)
	must(t, err)
	must(t, st.Encrypt(k.PublicKey()))
	rec, err := New(ws, st, Options{Detect: defaults()})
	must(t, err)
	must(t, try(rec, "wipe", deleteSrc(t, ws)))
	rec.Close()
	st.Close()

	st, err = store.Open(dir)
	must(t, err)
	defer st.Close()
	if _, err := Check(st); !errors.Is(err, ErrSealed) {
		t.Fatalf("a locked store was read as if it were fine: %v", err)
	}
	must(t, st.Unlock(k))
	c, err := Check(st)
	must(t, err)
	if len(c.Halted) != 1 || c.Halted[0].Rule != "delete" {
		t.Fatalf("the unlocked store: %+v", c)
	}
}

func TestAStoreThatIsNotThereIsNotMadeByLookingForIt(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "never")
	if store.Exists(dir) {
		t.Fatal("a missing directory exists")
	}
	if _, err := os.Stat(dir); err == nil {
		t.Fatal("Exists made the directory")
	}
	st, err := store.Open(dir)
	must(t, err)
	st.Close()
	if !store.Exists(dir) {
		t.Fatal("a store that was opened does not exist")
	}
	// A directory that is not a store is not one.
	other := t.TempDir()
	if store.Exists(other) {
		t.Fatal("an empty directory is a store")
	}
}
