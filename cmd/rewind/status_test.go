package main

import (
	"bytes"
	"fmt"
	"io"
	stdlog "log"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Vasant18/rewind"
	"github.com/Vasant18/rewind/anchor"
	"github.com/Vasant18/rewind/detect"
	"github.com/Vasant18/rewind/store"
	"github.com/Vasant18/rewind/vault"
	cpserver "github.com/Vasant18/veil/controlplane/server"
	cpstore "github.com/Vasant18/veil/controlplane/store"
)

func okErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// settings clears the command's flags, which are package variables.
func statusSettings(t *testing.T) {
	t.Helper()
	vaultSocket, vaultWorkspace, keyFile, anchorURL, arkURLs, arkName, arkDir = "", "", "", "", "", "", ""
	t.Cleanup(func() { vaultSocket, vaultWorkspace, keyFile, arkURLs = "", "", "", "" })
}

func statusRun(t *testing.T, dir string) (int, string) {
	t.Helper()
	var out bytes.Buffer
	code := status(dir, nil, &out)
	if n := strings.Count(out.String(), "\n"); n != 1 {
		t.Fatalf("status printed %d lines, want one: %q", n, out.String())
	}
	return code, strings.TrimSpace(out.String())
}

func statusFiles(t *testing.T) string {
	t.Helper()
	ws := filepath.Join(t.TempDir(), "ws")
	okErr(t, os.MkdirAll(ws, 0o755))
	for i := range 30 {
		okErr(t, os.WriteFile(filepath.Join(ws, fmt.Sprintf("f%02d.txt", i)), []byte("ordinary notes for the day\n"), 0o644))
	}
	return ws
}

func statusRecord(t *testing.T, ws string, st *store.Store) *rewind.Recorder {
	t.Helper()
	cfg := detect.Defaults()
	rec, err := rewind.New(ws, st, rewind.Options{Detect: &cfg})
	okErr(t, err)
	return rec
}

func statusWipe(t *testing.T, ws string) {
	t.Helper()
	ents, err := os.ReadDir(ws)
	okErr(t, err)
	for _, e := range ents[:25] {
		okErr(t, os.Remove(filepath.Join(ws, e.Name())))
	}
}

func TestStatusSaysOkHaltedAndOkAgain(t *testing.T) {
	statusSettings(t)
	dir := filepath.Join(t.TempDir(), "store")
	ws := statusFiles(t)
	st, err := store.Open(dir)
	okErr(t, err)
	statusRecord(t, ws, st).Close()
	st.Close()
	if code, line := statusRun(t, dir); code != 0 || line != "ok records=1 verified=chain" {
		t.Fatalf("a quiet store: %d %q", code, line)
	}

	// Something deletes files while nothing is recording; the next snapshot sees it.
	statusWipe(t, ws)
	st, err = store.Open(dir)
	okErr(t, err)
	statusRecord(t, ws, st).Close()
	st.Close()
	code, line := statusRun(t, dir)
	if code != 1 || line != "halted alarm=2 rule=delete act=pause alarms=1 records=2 verified=chain" {
		t.Fatalf("after an alarm: %d %q", code, line)
	}

	// A person has looked: resume, and it is fine again.
	st, err = store.Open(dir)
	okErr(t, err)
	rec := statusRecord(t, ws, st)
	okErr(t, rec.Resume("alice looked at it"))
	rec.Close()
	st.Close()
	if code, line := statusRun(t, dir); code != 0 || !strings.HasPrefix(line, "ok records=") {
		t.Fatalf("after a resume: %d %q", code, line)
	}
}

func TestStatusNeverSaysOkWhenItCannotSee(t *testing.T) {
	statusSettings(t)

	// No store named at all.
	if code, line := statusRun(t, ""); code != 2 || !strings.HasPrefix(line, "unknown: ") {
		t.Fatalf("no store named: %d %q", code, line)
	}

	// A path with no store: an error, and nothing made.
	missing := filepath.Join(t.TempDir(), "nothing")
	if code, line := statusRun(t, missing); code != 2 || !strings.Contains(line, "no store") {
		t.Fatalf("a missing store: %d %q", code, line)
	}
	if _, err := os.Stat(missing); err == nil {
		t.Fatal("looking at a store that is not there made it")
	}

	// A store with no records is not a quiet one.
	empty := filepath.Join(t.TempDir(), "empty")
	st, err := store.Open(empty)
	okErr(t, err)
	st.Close()
	if code, line := statusRun(t, empty); code != 2 || !strings.Contains(line, "no records") {
		t.Fatalf("an empty store: %d %q", code, line)
	}

	// An encrypted store with no key hides its alarms; with the key it shows them.
	enc := filepath.Join(t.TempDir(), "enc")
	ws := statusFiles(t)
	key, err := store.NewKey()
	okErr(t, err)
	st, err = store.Open(enc)
	okErr(t, err)
	okErr(t, st.Encrypt(key.PublicKey()))
	statusRecord(t, ws, st).Close()
	st.Close()
	statusWipe(t, ws)
	st, err = store.Open(enc)
	okErr(t, err)
	okErr(t, st.Unlock(key))
	statusRecord(t, ws, st).Close()
	st.Close()
	if code, line := statusRun(t, enc); code != 2 || !strings.Contains(line, "encrypted") {
		t.Fatalf("an encrypted store without its key reported %d %q", code, line)
	}
	priv, err := store.EncodePrivateKey(key)
	okErr(t, err)
	keyFile = filepath.Join(t.TempDir(), "key")
	okErr(t, os.WriteFile(keyFile, []byte(priv+"\n"), 0o600))
	if code, line := statusRun(t, enc); code != 1 || !strings.Contains(line, "rule=delete") {
		t.Fatalf("an encrypted store with its key: %d %q", code, line)
	}
	keyFile = ""

	// A store that is in use by a recorder cannot be read: unknown, never ok.
	busy := filepath.Join(t.TempDir(), "busy")
	st, err = store.Open(busy)
	okErr(t, err)
	statusRecord(t, statusFiles(t), st).Close()
	defer st.Close()
	if code, line := statusRun(t, busy); code != 2 || !strings.Contains(line, "in use") {
		t.Fatalf("a store another process holds: %d %q", code, line)
	}
}

func TestStatusThroughAVaultNeedsAWorkspaceAndMakesNoStore(t *testing.T) {
	statusSettings(t)
	root := t.TempDir()
	okErr(t, os.Chmod(root, 0o700))
	sd, err := os.MkdirTemp("/tmp", "rs-")
	okErr(t, err)
	t.Cleanup(func() { os.RemoveAll(sd) })
	socket := filepath.Join(sd, "v.sock")
	srv, err := vault.NewServer(root, stdlog.New(io.Discard, "", 0))
	okErr(t, err)
	l, err := net.Listen("unix", socket)
	okErr(t, err)
	go srv.Serve(l)
	t.Cleanup(func() { l.Close(); srv.Close() })

	vaultSocket = socket
	// No workspace named: unknown.
	if code, line := statusRun(t, ""); code != 2 || !strings.Contains(line, "-workspace") {
		t.Fatalf("no workspace: %d %q", code, line)
	}
	// A workspace nobody recorded: unknown, and the vault makes nothing for it.
	ws := statusFiles(t)
	vaultWorkspace = ws
	before, _ := os.ReadDir(root)
	if code, line := statusRun(t, ""); code != 2 || !strings.Contains(line, "no record") {
		t.Fatalf("an unrecorded workspace: %d %q", code, line)
	}
	if after, _ := os.ReadDir(root); len(after) != len(before) {
		t.Fatal("asking the vault about a workspace made a store")
	}
	// Recorded through the vault, it reads ok, then halted.
	st, err := vault.Open(socket, ws, true)
	okErr(t, err)
	statusRecord(t, ws, st).Close()
	st.Close()
	if code, line := statusRun(t, ""); code != 0 || line != "ok records=1 verified=chain" {
		t.Fatalf("a recorded workspace: %d %q", code, line)
	}
	statusWipe(t, ws)
	st, err = vault.Open(socket, ws, true)
	okErr(t, err)
	statusRecord(t, ws, st).Close()
	st.Close()
	if code, line := statusRun(t, ""); code != 1 || !strings.HasPrefix(line, "halted alarm=2 rule=delete") {
		t.Fatalf("after an alarm through the vault: %d %q", code, line)
	}
}

func TestStatusPrintsOneCleanLine(t *testing.T) {
	statusSettings(t)
	var out bytes.Buffer
	if code := status("", []string{"extra"}, &out); code != 2 || out.String() != "unknown: status takes no arguments\n" {
		t.Fatalf("%d %q", code, out.String())
	}
	out.Reset()
	// A path with escapes and newlines cannot make a second line or move a terminal.
	hostile := filepath.Join(t.TempDir(), "x\n\x1b[2Jhalted alarm=1")
	if code := status(hostile, nil, &out); code != 2 || strings.Count(out.String(), "\n") != 1 || strings.ContainsRune(out.String(), 0x1b) {
		t.Fatalf("%d %q", code, out.String())
	}
}

func TestAnAlarmFieldIsOneWordOnTheLine(t *testing.T) {
	for in, want := range map[string]string{
		"delete":      "delete",
		"two words":   "two_words",
		"tab\there":   "tab_here",
		"esc\x1b[2Jx": "esc?[2Jx",
		"":            "-",
		"new\nline":   "new?line",
	} {
		if got := token(in); got != want {
			t.Errorf("token(%q) = %q, want %q", in, got, want)
		}
	}
}

// historyWithAnAlarm is a directory store whose timeline is snapshot, alarm,
// resume, snapshot: the alarm is record 2.
func historyWithAnAlarm(t *testing.T, opt rewind.Options) (dir, ws string) {
	t.Helper()
	dir = filepath.Join(t.TempDir(), "store")
	ws = statusFiles(t)
	cfg := detect.Defaults()
	opt.Detect = &cfg
	open := func(f func(*rewind.Recorder)) {
		st, err := store.Open(dir)
		okErr(t, err)
		rec, err := rewind.New(ws, st, opt)
		okErr(t, err)
		if f != nil {
			f(rec)
		}
		rec.Close()
		st.Close()
	}
	open(nil)
	statusWipe(t, ws)
	open(nil) // the alarm
	open(func(r *rewind.Recorder) { okErr(t, r.Resume("alice looked at it")) })
	return dir, ws
}

func timelineLines(t *testing.T, dir string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "timeline"))
	okErr(t, err)
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

func writeTimeline(t *testing.T, dir string, lines []string) {
	t.Helper()
	okErr(t, os.WriteFile(filepath.Join(dir, "timeline"), []byte(strings.Join(lines, "\n")+"\n"), 0o600))
}

func TestStatusDoesNotTrustAHistoryThatWasChanged(t *testing.T) {
	statusSettings(t)

	// The store as it was: the alarm was resumed, so it is fine, and verified.
	dir, _ := historyWithAnAlarm(t, rewind.Options{})
	if code, line := statusRun(t, dir); code != 0 || !strings.HasSuffix(line, "verified=chain") {
		t.Fatalf("the untouched store: %d %q", code, line)
	}

	edit := func(name string, change func(dir string, lines []string)) {
		t.Helper()
		d := filepath.Join(t.TempDir(), "copy")
		okErr(t, os.CopyFS(d, os.DirFS(dir)))
		t.Cleanup(func() { os.Chmod(filepath.Join(d, "objects"), 0o700) })
		change(d, timelineLines(t, d))
		code, line := statusRun(t, d)
		if code != 2 || !strings.HasPrefix(line, "unknown: ") {
			t.Errorf("%s: exit %d, %q: a changed history must be unknown", name, code, line)
		}
	}
	// An alarm record edited so it names a harmless rule.
	edit("an edited alarm", func(d string, l []string) {
		l[1] = strings.Replace(l[1], `"rule":"delete"`, `"rule":"noted"`, 1)
		writeTimeline(t, d, l)
	})
	// An alarm record removed from the middle.
	edit("a removed record", func(d string, l []string) {
		writeTimeline(t, d, append(l[:1:1], l[2:]...))
	})
	// A store whose objects cannot be read at all.
	edit("an unreadable object directory", func(d string, _ []string) {
		okErr(t, os.Chmod(filepath.Join(d, "objects"), 0))
	})
	// An object the record refers to, damaged.
	edit("a damaged object", func(d string, _ []string) {
		var victim string
		filepath.WalkDir(filepath.Join(d, "objects"), func(p string, e os.DirEntry, _ error) error {
			if victim == "" && e.Type().IsRegular() {
				victim = p
			}
			return nil
		})
		okErr(t, os.Chmod(victim, 0o600))
		okErr(t, os.WriteFile(victim, []byte("not what was written"), 0o600))
	})
}

func controlPlane(t *testing.T) *httptest.Server {
	t.Helper()
	const admin, planeToken = "admin-token-0123456789", "rewind-plane-token-0123"
	db, err := cpstore.Open(filepath.Join(t.TempDir(), "cp.db"))
	okErr(t, err)
	srv, err := cpserver.New(db, admin, map[string]string{"laptop": planeToken})
	okErr(t, err)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() { ts.Close(); db.Close() })
	t.Setenv("REWIND_ANCHOR_TOKEN", planeToken)
	return ts
}

// A cut tail leaves the chain whole, so only the control plane's copy can see
// it: with -anchor it is unknown, without it the line says verified=chain only.
func TestStatusHoldsTheRecordToItsAnchorsWhenOneIsGiven(t *testing.T) {
	statusSettings(t)
	ts := controlPlane(t)
	client := anchor.New(ts.URL, "rewind-plane-token-0123")
	dir, _ := historyWithAnAlarm(t, rewind.Options{Anchor: client})

	anchorURL = ts.URL
	if code, line := statusRun(t, dir); code != 0 || !strings.HasSuffix(line, "verified=chain+anchors") {
		t.Fatalf("an anchored store: %d %q", code, line)
	}

	// Someone cuts the last two records, the alarm's resume and a snapshot,
	// leaving the alarm that has not been resumed... or, worse, the quiet start.
	cut := filepath.Join(t.TempDir(), "cut")
	okErr(t, os.CopyFS(cut, os.DirFS(dir)))
	writeTimeline(t, cut, timelineLines(t, cut)[:1])
	anchorURL = ""
	if code, line := statusRun(t, cut); code != 0 || !strings.HasSuffix(line, "verified=chain") {
		t.Fatalf("a cut history without anchors reads as the chain alone can see it: %d %q", code, line)
	}
	anchorURL = ts.URL
	if code, line := statusRun(t, cut); code != 2 || !strings.Contains(line, "anchors") {
		t.Fatalf("a cut history held to its anchors: %d %q", code, line)
	}

	// A different store for the same workspace, put in its place.
	swapped := filepath.Join(t.TempDir(), "swapped")
	st, err := store.Open(swapped)
	okErr(t, err)
	cfg := detect.Defaults()
	_, ws := historyWithAnAlarm(t, rewind.Options{Anchor: client})
	rec, err := rewind.New(ws, st, rewind.Options{Detect: &cfg})
	okErr(t, err)
	rec.Close()
	st.Close()
	if code, line := statusRun(t, swapped); code != 2 || !strings.Contains(line, "anchors") {
		t.Fatalf("a replaced store held to its anchors: %d %q", code, line)
	}

	// A control plane that cannot be reached is not a clean bill of health.
	ts.Close()
	if code, line := statusRun(t, dir); code != 2 || !strings.Contains(line, "anchors could not be checked") {
		t.Fatalf("an unreachable control plane: %d %q", code, line)
	}
}

// An alarm that is the newest record is the one to edit, and the store cuts a
// last record that does not check off when it is opened, as crash recovery. A
// status check must neither report ok over it nor do that cutting.
func TestStatusDoesNotRepairOrTrustAnEditedNewestRecord(t *testing.T) {
	statusSettings(t)
	dir := filepath.Join(t.TempDir(), "store")
	ws := statusFiles(t)
	cfg := detect.Defaults()
	for i := range 2 {
		if i == 1 {
			statusWipe(t, ws)
		}
		st, err := store.Open(dir)
		okErr(t, err)
		rec, err := rewind.New(ws, st, rewind.Options{Detect: &cfg})
		okErr(t, err)
		rec.Close()
		st.Close()
	}
	if code, line := statusRun(t, dir); code != 1 || !strings.Contains(line, "alarm=2") {
		t.Fatalf("the unedited store: %d %q", code, line)
	}

	for name, c := range map[string]struct {
		damage  func(last string) string
		newline bool // whether the file still ends in one, as it does after an edit but not after a crash
	}{
		"an edited alarm":     {func(l string) string { return strings.Replace(l, `"rule":"delete"`, `"rule":"noted"`, 1) }, true},
		"a crash-torn line":   {func(l string) string { return l[:len(l)/2] }, false},
		"a line with no hash": {func(l string) string { return strings.SplitN(l, " ", 2)[1] }, true},
	} {
		d := filepath.Join(t.TempDir(), "copy")
		okErr(t, os.CopyFS(d, os.DirFS(dir)))
		lines := timelineLines(t, d)
		lines[len(lines)-1] = c.damage(lines[len(lines)-1])
		raw := strings.Join(lines, "\n")
		if c.newline {
			raw += "\n"
		}
		okErr(t, os.WriteFile(filepath.Join(d, "timeline"), []byte(raw), 0o600))
		before, err := os.ReadFile(filepath.Join(d, "timeline"))
		okErr(t, err)

		code, line := statusRun(t, d)
		if code != 2 || !strings.Contains(line, "newest record") {
			t.Errorf("%s: exit %d, %q: want unknown", name, code, line)
		}
		after, err := os.ReadFile(filepath.Join(d, "timeline"))
		okErr(t, err)
		if !bytes.Equal(before, after) {
			t.Errorf("%s: status changed the timeline, and with it the evidence", name)
		}
	}
}
