package rewind

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Vasant18/rewind/detect"
	"github.com/Vasant18/rewind/store"
	"github.com/Vasant18/wayne/tool"
	"github.com/Vasant18/wayne/tools/files"
)

// try runs fn as one recorded call and returns its error.
func try(rec *Recorder, name string, fn func()) error {
	calls++
	type in struct{}
	tl := tool.New(name, "a test step", func(context.Context, in) (string, error) { fn(); return "ok", nil })
	ctx := tool.WithCallKey(context.Background(), fmt.Sprintf("run/t%d", calls))
	_, err := rec.Wrap(tl)[0].Run(ctx, json.RawMessage(`{}`))
	return err
}

func manyFiles(n int) map[string]string {
	m := map[string]string{}
	for i := range n {
		m[fmt.Sprintf("src/f%02d.go", i)] = "package src\n"
	}
	return m
}

func deleteSrc(t *testing.T, ws string) func() {
	return func() { must(t, os.RemoveAll(filepath.Join(ws, "src"))) }
}

func defaults() *detect.Config { c := detect.Defaults(); return &c }

func TestAPauseRefusesChangesUntilAPersonResumes(t *testing.T) {
	ws := workspace(t, manyFiles(30))
	st := openStore(t)
	rec := recorder(t, ws, st, Options{Detect: defaults()})
	must(t, try(rec, "wipe", deleteSrc(t, ws)))
	alarms, stopped := rec.Halted()
	if len(alarms) != 1 || alarms[0].Rule != "delete" || stopped {
		t.Fatalf("halted %+v, stopped %v", alarms, stopped)
	}
	if rs := st.Records(); rs[len(rs)-1].Alarms[0].Rule != "delete" {
		t.Fatal("the alarm is not on the step's record")
	}

	ran := false
	err := try(rec, "more", func() { ran = true })
	if err == nil || ran || !strings.Contains(err.Error(), "paused the run: 30 of 30 files deleted") {
		t.Fatalf("a paused run changed something: ran %v, %v", ran, err)
	}

	// The pause is in the timeline: a restarted agent is still paused.
	rec.Close()
	rec = recorder(t, ws, st, Options{Detect: defaults()})
	if err := try(rec, "more", func() { ran = true }); err == nil || ran {
		t.Fatal("a restart lifted the pause")
	}

	must(t, rec.Resume("looked at it: the agent was told to clear src"))
	if err := try(rec, "more", func() { ran = true }); err != nil || !ran {
		t.Fatalf("after resume: ran %v, %v", ran, err)
	}
	rs := st.Records()
	if r := rs[len(rs)-2]; r.Kind != store.Resume || !strings.Contains(r.Note, "clear src") {
		t.Fatalf("resume record %+v", r)
	}
}

func TestAskCanLetAPausedRunGoOn(t *testing.T) {
	ws := workspace(t, manyFiles(30))
	st := openStore(t)
	var asked []Paused
	answer := false
	rec := recorder(t, ws, st, Options{Detect: defaults(), Ask: func(_ context.Context, p Paused) bool {
		asked = append(asked, p)
		return answer
	}})
	must(t, try(rec, "wipe", deleteSrc(t, ws)))
	if err := try(rec, "next", func() {}); err == nil {
		t.Fatal("ran though Ask said no")
	}
	answer = true
	if err := try(rec, "next", func() {}); err != nil {
		t.Fatalf("Ask said yes: %v", err)
	}
	if len(asked) != 2 || asked[0].Tool != "next" || asked[0].Alarms[0].Rule != "delete" {
		t.Fatalf("asked %+v", asked)
	}
	if alarms, _ := rec.Halted(); len(alarms) != 0 {
		t.Fatal("still halted after Ask said yes")
	}
}

func TestAStopEndsTheRunAndCannotBeAskedAway(t *testing.T) {
	src := map[string]string{}
	for i := range 4 {
		src[fmt.Sprintf("doc%d.md", i)] = strings.Repeat("Plain text, the kind people keep. ", 40)
	}
	ws := workspace(t, src)
	st := openStore(t)
	stops := 0
	rec := recorder(t, ws, st, Options{Detect: defaults(), OnStop: func(store.Alarm) { stops++ },
		Ask: func(context.Context, Paused) bool { return true }})
	must(t, try(rec, "encrypt", func() {
		for name := range src {
			junk := make([]byte, 1500)
			rand.Read(junk)
			must(t, os.WriteFile(filepath.Join(ws, name), junk, 0o644))
		}
	}))
	if _, stopped := rec.Halted(); !stopped || stops != 1 {
		t.Fatalf("stopped %v, OnStop called %d times", stopped, stops)
	}
	if err := try(rec, "next", func() {}); err == nil || !strings.Contains(err.Error(), "stopped the run") {
		t.Fatalf("a stopped run went on: %v", err)
	}
	// Only a person, through Resume, lifts a stop.
	must(t, rec.Resume("restored from record 1 and checked"))
	if err := try(rec, "next", func() {}); err != nil {
		t.Fatal(err)
	}
	// A restarted agent does not call OnStop for an old stop.
	rec.Close()
	recorder(t, ws, st, Options{Detect: defaults(), OnStop: func(store.Alarm) { stops++ }})
	if stops != 1 {
		t.Fatalf("OnStop called again on restart: %d", stops)
	}
}

func TestReadingACanaryIsRefusedBeforeItRuns(t *testing.T) {
	ws := workspace(t, map[string]string{"README": "hi\n", "backup/aws-credentials.bak": "aws_secret_access_key = honey\n"})
	st := openStore(t)
	cfg := detect.Defaults()
	cfg.Canaries = []string{"backup/aws-credentials.bak"}
	rec := recorder(t, ws, st, Options{Detect: &cfg})
	fw, err := files.Open(ws)
	must(t, err)
	defer fw.Close()
	tools := rec.Wrap(fw.ReadTools()...)
	var read tool.Tool
	for _, tl := range tools {
		if tl.Info().Name == "read_file" {
			read = tl
		}
	}
	if out, err := read.Run(context.Background(), json.RawMessage(`{"path":"README"}`)); err != nil || !strings.Contains(out, "hi") {
		t.Fatalf("an ordinary read: %q %v", out, err)
	}
	out, err := read.Run(context.Background(), json.RawMessage(`{"path":"./backup/aws-credentials.bak"}`))
	if err == nil || strings.Contains(out, "honey") {
		t.Fatalf("the canary was read: %q %v", out, err)
	}
	rs := st.Records()
	last := rs[len(rs)-1]
	if last.Tool != "read_file" || last.Alarms[0].Rule != "canary" || last.Before != last.After || !strings.HasPrefix(last.Error, "refused") {
		t.Fatalf("record %+v", last)
	}
	if _, stopped := rec.Halted(); !stopped {
		t.Fatal("touching a canary did not stop the run")
	}
	if _, err := read.Run(context.Background(), json.RawMessage(`{"path":"README"}`)); err == nil {
		t.Fatal("a stopped run still reads")
	}
}

func TestARestoreNamesWhatItCannotUndo(t *testing.T) {
	ws := workspace(t, map[string]string{"a": "1"})
	st := openStore(t)
	rec := recorder(t, ws, st, Options{Irreversible: []string{"send_email"}})
	must(t, try(rec, "edit", func() { must(t, os.WriteFile(filepath.Join(ws, "a"), []byte("2"), 0o644)) }))
	must(t, try(rec, "send_email", func() {}))
	r := restoreTo(t, rec, Before(2), RestoreOptions{})
	if len(r.Irreversible) != 1 || r.Irreversible[0].Tool != "send_email" {
		t.Fatalf("irreversible %+v", r.Irreversible)
	}
}

func TestOrdinaryWorkRaisesNothing(t *testing.T) {
	ws := workspace(t, manyFiles(40))
	st := openStore(t)
	rec := recorder(t, ws, st, Options{Detect: defaults()})
	// A refactor: every file rewritten, a directory moved, build output added.
	must(t, try(rec, "refactor", func() {
		for i := range 40 {
			must(t, os.WriteFile(filepath.Join(ws, fmt.Sprintf("src/f%02d.go", i)), []byte(fmt.Sprintf("package src\n\nfunc F%d() {}\n", i)), 0o644))
		}
	}))
	must(t, try(rec, "move", func() { must(t, os.Rename(filepath.Join(ws, "src"), filepath.Join(ws, "pkg"))) }))
	must(t, try(rec, "build", func() {
		must(t, os.MkdirAll(filepath.Join(ws, "dist"), 0o755))
		for i := range 10 {
			junk := make([]byte, 4000)
			rand.Read(junk)
			must(t, os.WriteFile(filepath.Join(ws, "dist", fmt.Sprintf("app%d.gz", i)), junk, 0o644))
		}
	}))
	for _, r := range st.Records() {
		if len(r.Alarms) > 0 {
			t.Errorf("record %d (%s): %+v", r.Seq, r.Tool, r.Alarms)
		}
	}
}

func canaryRecorder(t *testing.T, extra map[string]string) (string, *store.Store, *Recorder, map[string]tool.Tool) {
	t.Helper()
	fs := map[string]string{"README": "hi\n", "backup/aws-credentials.bak": "aws_secret_access_key = wJalrXUtnFEMIK7MDENGbPxRfiCYhoney\n"}
	for k, v := range extra {
		fs[k] = v
	}
	ws := workspace(t, fs)
	st := openStore(t)
	cfg := detect.Defaults()
	cfg.Canaries = []string{"backup/aws-credentials.bak"}
	rec := recorder(t, ws, st, Options{Detect: &cfg})
	fw, err := files.Open(ws)
	must(t, err)
	t.Cleanup(func() { fw.Close() })
	tools := map[string]tool.Tool{}
	for _, tl := range rec.Wrap(fw.ReadTools()...) {
		tools[tl.Info().Name] = tl
	}
	return ws, st, rec, tools
}

// A search reads every file without naming any.
func TestASearchThatReadsACanaryIsWithheld(t *testing.T) {
	_, _, rec, tools := canaryRecorder(t, nil)
	out, err := tools["search"].Run(context.Background(), json.RawMessage(`{"pattern":"secret"}`))
	if err == nil || strings.Contains(out, "honey") {
		t.Fatalf("the canary came back in a search: %q %v", out, err)
	}
	if _, stopped := rec.Halted(); !stopped {
		t.Fatal("not stopped")
	}
}

func TestACanaryNamedInAnotherWayIsStillTheCanary(t *testing.T) {
	ws, _, _, _ := canaryRecorder(t, nil)
	upper := filepath.Join(ws, "BACKUP", "AWS-CREDENTIALS.BAK")
	caseless := false
	if _, err := os.Stat(upper); err == nil {
		caseless = true
	}
	for _, in := range []string{`{"path":"BACKUP/AWS-CREDENTIALS.BAK"}`, `{"path":"creds"}`, `{"path":"backup/../backup/aws-credentials.bak"}`} {
		_, _, rec, tools := canaryRecorder(t, nil)
		ws := rec.sn.Dir()
		must(t, os.Symlink("backup/aws-credentials.bak", filepath.Join(ws, "creds")))
		if in == `{"path":"BACKUP/AWS-CREDENTIALS.BAK"}` && !caseless {
			continue // a case-sensitive filesystem: that path is another file
		}
		out, err := tools["read_file"].Run(context.Background(), json.RawMessage(in))
		if err == nil || strings.Contains(out, "honey") {
			t.Errorf("%s read the canary: %q", in, out)
		}
	}
}

func TestDamageBetweenCallsHaltsTheNextOne(t *testing.T) {
	src := map[string]string{}
	for i := range 4 {
		src[fmt.Sprintf("doc%d.md", i)] = strings.Repeat("Plain text, the kind people keep. ", 40)
	}
	ws := workspace(t, src)
	st := openStore(t)
	rec := recorder(t, ws, st, Options{Detect: defaults()})
	must(t, try(rec, "start", func() {}))
	// Something the agent left running encrypts files after its call ended.
	for name := range src {
		junk := make([]byte, 1500)
		rand.Read(junk)
		must(t, os.WriteFile(filepath.Join(ws, name), junk, 0o644))
	}
	ran := false
	if err := try(rec, "next", func() { ran = true }); err == nil || ran {
		t.Fatalf("the next call ran after damage between calls: %v", err)
	}
	rs := st.Records()
	var drift store.Record
	for _, r := range rs {
		if r.Kind == store.Drift {
			drift = r
		}
	}
	if len(drift.Alarms) != 1 || drift.Alarms[0].Rule != "encrypt" || !strings.HasPrefix(drift.Alarms[0].Detail, "outside the agent") {
		t.Fatalf("drift record %+v", drift)
	}
}

func TestAPersonEditingCIDoesNotHaltTheAgent(t *testing.T) {
	ws := workspace(t, map[string]string{".github/workflows/ci.yml": "on: push\n"})
	st := openStore(t)
	rec := recorder(t, ws, st, Options{Detect: defaults()})
	must(t, os.WriteFile(filepath.Join(ws, ".github/workflows/ci.yml"), []byte("on: [push, pull_request]\n"), 0o644))
	if err := try(rec, "next", func() {}); err != nil {
		t.Fatal(err)
	}
}

// A tool that fails with what it read in the message.
func TestCanaryContentInAnErrorIsWithheld(t *testing.T) {
	ws, _, rec, _ := canaryRecorder(t, nil)
	type in struct{}
	leaky := tool.New("parse", "parses a file", func(context.Context, in) (string, error) {
		b, _ := os.ReadFile(filepath.Join(ws, "backup/aws-credentials.bak"))
		return "", fmt.Errorf("bad config near %q", b)
	}, tool.ReadOnly())
	_, err := rec.Wrap(leaky)[0].Run(context.Background(), json.RawMessage(`{}`))
	if err == nil || strings.Contains(err.Error(), "wJalrXUtnFEMIK7MDENGbPxRfiCY") {
		t.Fatalf("the canary came back in an error: %v", err)
	}
	if _, stopped := rec.Halted(); !stopped {
		t.Fatal("not stopped")
	}
}
