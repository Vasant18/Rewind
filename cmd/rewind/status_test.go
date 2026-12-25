package main

import (
	"bytes"
	"fmt"
	"io"
	stdlog "log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Vasant18/rewind"
	"github.com/Vasant18/rewind/detect"
	"github.com/Vasant18/rewind/store"
	"github.com/Vasant18/rewind/vault"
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
	if code, line := statusRun(t, dir); code != 0 || line != "ok records=1" {
		t.Fatalf("a quiet store: %d %q", code, line)
	}

	// Something deletes files while nothing is recording; the next snapshot sees it.
	statusWipe(t, ws)
	st, err = store.Open(dir)
	okErr(t, err)
	statusRecord(t, ws, st).Close()
	st.Close()
	code, line := statusRun(t, dir)
	if code != 1 || line != "halted alarm=2 rule=delete act=pause alarms=1 records=2" {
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
	if code, line := statusRun(t, ""); code != 0 || line != "ok records=1" {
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
