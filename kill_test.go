package rewind

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/Vasant18/rewind/detect"
	"github.com/Vasant18/rewind/store"
	"github.com/Vasant18/wayne/tool"
)

// TestKillChild is the process the kill tests kill. It does nothing unless
// started by one of them.
func TestKillChild(t *testing.T) {
	mode := os.Getenv("REWIND_KILL_CHILD")
	if mode == "" {
		t.Skip("run by the kill tests")
	}
	ws, dir := os.Getenv("REWIND_KILL_WS"), os.Getenv("REWIND_KILL_STORE")
	st, err := store.Open(dir)
	must(t, err)
	rec, err := New(ws, st, Options{Detect: &detect.Config{}})
	must(t, err)
	// Started: from here on a kill lands in the work, however slowly the
	// process got going.
	must(t, os.WriteFile(os.Getenv("REWIND_KILL_READY"), nil, 0o600))
	switch mode {
	case "record":
		seed, _ := strconv.ParseUint(os.Getenv("REWIND_KILL_SEED"), 10, 64)
		r := rand.New(rand.NewPCG(seed, 5))
		type in struct{}
		for i := 0; ; i++ {
			tl := tool.New("churn", "changes files", func(context.Context, in) (string, error) {
				for range 1 + r.IntN(3) {
					p := filepath.Join(ws, fmt.Sprintf("f%02d", r.IntN(40)))
					switch n := r.IntN(10); {
					case n == 0:
						os.Remove(p)
					case n == 1:
						os.WriteFile(p, junk(r, 600<<10), 0o644) // several chunks
					default:
						os.WriteFile(p, junk(r, 1+r.IntN(4096)), 0o644)
					}
				}
				return "ok", nil
			})
			ctx := tool.WithCallKey(context.Background(), fmt.Sprintf("run/k%d", i))
			if _, err := rec.Wrap(tl)[0].Run(ctx, json.RawMessage(`{}`)); err != nil {
				t.Fatal(err)
			}
		}
	case "restore":
		if _, err := rec.Restore(Before(2), RestoreOptions{}); err != nil {
			t.Fatal(err)
		}
	}
}

func junk(r *rand.Rand, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(r.Uint32())
	}
	return b
}

// kill runs the child and kills it at a random moment once it has started
// its work, or lets it finish.
func kill(t *testing.T, mode, ws, dir string, seed uint64, after time.Duration) {
	t.Helper()
	ready := filepath.Join(t.TempDir(), "ready")
	cmd := exec.Command(os.Args[0], "-test.run=^TestKillChild$", "-test.count=1")
	cmd.Env = append(os.Environ(), "REWIND_KILL_CHILD="+mode, "REWIND_KILL_WS="+ws, "REWIND_KILL_STORE="+dir,
		"REWIND_KILL_SEED="+strconv.FormatUint(seed, 10), "REWIND_KILL_READY="+ready)
	must(t, cmd.Start())
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	for start := time.Now(); time.Since(start) < 30*time.Second; time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat(ready); err == nil {
			break
		}
	}
	select {
	case <-time.After(after):
		cmd.Process.Signal(syscall.SIGKILL)
		<-done
	case err := <-done:
		if err != nil && mode == "record" {
			t.Fatalf("the child failed before it was killed: %v", err)
		}
	}
}

// afterACrash checks what a crash must leave: a store that verifies, and a
// recorder that starts again with the timeline matching the disk.
func afterACrash(t *testing.T, ws, dir string) {
	t.Helper()
	rep, err := store.Verify(dir)
	if err != nil || !rep.OK() {
		t.Fatalf("after a kill the store does not verify: %v %q", err, rep.Problems)
	}
	st, err := store.Open(dir)
	must(t, err)
	defer st.Close()
	rec, err := New(ws, st, Options{Detect: &detect.Config{}})
	must(t, err)
	defer rec.Close()
	rs := st.Records()
	r, err := rec.Restore(After(int64(len(rs))), RestoreOptions{DryRun: true})
	must(t, err)
	if len(r.Plan.Actions) != 0 {
		t.Fatalf("the timeline does not end where the disk is: %d actions to get there", len(r.Plan.Actions))
	}
}

func TestAKilledRecorderLeavesAStoreThatGoesOn(t *testing.T) {
	if testing.Short() {
		t.Skip("slow")
	}
	ws := workspace(t, manyFiles(40))
	before := state(t, ws)
	dir := filepath.Join(t.TempDir(), "store")
	r := rand.New(rand.NewPCG(1, 2))
	for i := range 25 {
		kill(t, "record", ws, dir, uint64(i), time.Duration(30+r.IntN(250))*time.Millisecond)
		afterACrash(t, ws, dir)
	}
	st, err := store.Open(dir)
	must(t, err)
	defer st.Close()
	steps := 0
	for _, rec := range st.Records() {
		if rec.Kind == store.Step {
			steps++
		}
	}
	if steps < 25 {
		t.Fatalf("only %d steps recorded over 25 runs", steps)
	}
	// After all the crashes, the very first state is still there to go back to.
	rec, err := New(ws, st, Options{Detect: &detect.Config{}})
	must(t, err)
	defer rec.Close()
	restoreTo(t, rec, Before(2), RestoreOptions{})
	same(t, "back to before the first step", state(t, ws), before)
	t.Logf("%d steps recorded across 25 kills", steps)
}

func TestAKilledRestoreFinishesWhenRunAgain(t *testing.T) {
	if testing.Short() {
		t.Skip("slow")
	}
	files := manyFiles(150)
	for i := range 6 {
		files[fmt.Sprintf("big%d.bin", i)] = string(junk(rand.New(rand.NewPCG(uint64(i), 1)), 700<<10))
	}
	ws := workspace(t, files)
	want := state(t, ws)
	dir := filepath.Join(t.TempDir(), "store")
	st, err := store.Open(dir)
	must(t, err)
	rec, err := New(ws, st, Options{Detect: &detect.Config{}})
	must(t, err)
	must(t, try(rec, "wreck", func() { // record 2
		must(t, os.RemoveAll(filepath.Join(ws, "src")))
		for i := range 6 {
			must(t, os.WriteFile(filepath.Join(ws, fmt.Sprintf("big%d.bin", i)), []byte("gone"), 0o644))
		}
	}))
	rec.Close()
	st.Close()

	r := rand.New(rand.NewPCG(3, 4))
	partial := 0
	for i := range 10 {
		wrecked := state(t, ws)
		kill(t, "restore", ws, dir, uint64(i), time.Duration(5+r.IntN(120))*time.Millisecond)
		if now := state(t, ws); differ(now, wrecked) && differ(now, want) {
			partial++ // the kill landed in the middle of the restore
		}
		afterACrash(t, ws, dir)
		st, err := store.Open(dir)
		must(t, err)
		rec, err := New(ws, st, Options{Detect: &detect.Config{}})
		must(t, err)
		restoreTo(t, rec, Before(2), RestoreOptions{})
		same(t, fmt.Sprintf("restore run again after kill %d", i+1), state(t, ws), want)
		// Wreck it again for the next kill.
		must(t, try(rec, "wreck", func() {
			must(t, os.RemoveAll(filepath.Join(ws, "src")))
			os.WriteFile(filepath.Join(ws, "big0.bin"), []byte("gone"), 0o644)
		}))
		rec.Close()
		st.Close()
	}
	t.Logf("%d of 10 kills landed in the middle of a restore", partial)
}

func differ(a, b map[string]string) bool {
	if len(a) != len(b) {
		return true
	}
	for k, v := range a {
		if b[k] != v {
			return true
		}
	}
	return false
}
