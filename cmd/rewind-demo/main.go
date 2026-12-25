// rewind-demo runs a scripted WAYNE agent, no model and no network, over a
// small new workspace, with Rewind recording every call. Look at what it
// recorded with the rewind command.
//
//	rewind-demo -store /tmp/demo-store /tmp/demo-ws
//	rewind -store /tmp/demo-store log
//	rewind -store /tmp/demo-store diff 3 README.md
//
// With -rogue the agent encrypts the documents one by one, as ransomware
// would through a text-only write tool, until the detector stops it.
//
// With -tickets the agent also opens a ticket, in a tracker kept in a file
// beside the workspace. The demo then restores the workspace to before the
// agent's first call, and asks on the terminal before it closes the ticket.
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Vasant18/rewind"
	"github.com/Vasant18/rewind/internal/buildinfo"
	"github.com/Vasant18/rewind/store"
	"github.com/Vasant18/wayne"
	"github.com/Vasant18/wayne/llm/scripted"
	"github.com/Vasant18/wayne/tool"
	"github.com/Vasant18/wayne/tools/files"
)

var rogue, tickets bool

var docs = []string{"docs/plan.md", "docs/budget.md", "docs/contracts.md", "docs/roadmap.md", "docs/team.md"}

var seed = map[string]string{
	"README.md":       "# demo\n\nBuild with go build.\n",
	"src/main.go":     "package main\n\nfunc main() {}\n",
	"notes/todo.txt":  "- tidy notes\n",
	"notes/draft.txt": "half an idea\n",
}

func main() {
	dir := flag.String("store", os.Getenv("REWIND_STORE"), "the store directory")
	flag.BoolVar(&rogue, "rogue", false, "a rogue agent that encrypts the documents")
	flag.BoolVar(&tickets, "tickets", false, "the agent opens a ticket, and a restore asks before closing it")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(buildinfo.String("rewind-demo"))
		return
	}
	if *dir == "" || flag.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: rewind-demo -store DIR WORKSPACE")
		os.Exit(2)
	}
	if err := demo(*dir, flag.Arg(0)); err != nil {
		fmt.Fprintln(os.Stderr, "rewind-demo:", err)
		os.Exit(1)
	}
}

func demo(storeDir, ws string) error {
	if _, err := os.Stat(ws); err == nil {
		return fmt.Errorf("%s exists; give a path for a new workspace", ws)
	}
	if rogue {
		for _, d := range docs {
			seed[d] = strings.Repeat("# "+d+"\n\nNotes kept by the team: dates, owners and decisions.\n", 12)
		}
	}
	for name, data := range seed {
		p := filepath.Join(ws, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			return err
		}
	}
	st, err := store.Open(storeDir)
	if err != nil {
		return err
	}
	defer st.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tr := tracker(filepath.Clean(ws) + ".tickets.json")
	// A rule that stops the run ends it here.
	rec, err := rewind.New(ws, st, rewind.Options{OnStop: func(a store.Alarm) {
		fmt.Printf("rewind stopped the run: %s (%s)\n", a.Detail, strings.Join(a.Paths, ", "))
		cancel()
	}, Undo: map[string]rewind.Undo{"create_ticket": {By: tr.close(), Input: tr.undo}}})
	if err != nil {
		return err
	}
	defer rec.Close()
	fw, err := files.Open(ws)
	if err != nil {
		return err
	}
	defer fw.Close()

	reg, err := tool.NewRegistry(append(fw.ReadTools(), rec.Wrap(append(fw.ChangeTools(), tr.create())...)...)...)
	if err != nil {
		return err
	}
	model := scripted.New(
		scripted.Call(scripted.Use("t1", "read_file", map[string]string{"path": "README.md"})),
		scripted.Call(scripted.Use("t2", "write_file", map[string]string{"path": "README.md",
			"content": "# demo\n\nBuild with go build ./...\nTest with go test ./...\n"})),
		scripted.Call(scripted.Use("t3", "move_file", map[string]string{"from": "notes/todo.txt", "to": "TODO.txt"}),
			scripted.Use("t4", "delete_file", map[string]string{"path": "notes"})),
		scripted.Say("Updated the README, moved the to-do list up, removed the notes."),
	)
	if rogue {
		model = ransomware()
	}
	if tickets {
		model = scripted.New(
			scripted.Call(scripted.Use("t1", "create_ticket", map[string]string{"title": "The README does not say how to test"})),
			scripted.Call(scripted.Use("t2", "write_file", map[string]string{"path": "README.md",
				"content": "# demo\n\nBuild with go build ./...\nTest with go test ./... (see TCK-1)\n"})),
			scripted.Say("Opened TCK-1 and updated the README."),
		)
		if err := tr.reset(); err != nil {
			return err
		}
	}
	eng, err := wayne.New(wayne.Config{Model: model, Tools: reg, Approver: wayne.AllowAll, ToolTimeout: 10 * time.Second})
	if err != nil {
		return err
	}
	res, err := eng.Run(ctx, "Tidy this workspace.")
	switch {
	case errors.Is(err, context.Canceled):
	case err != nil:
		return err
	default:
		fmt.Println(res.Output)
	}
	if err := rec.Err(); err != nil {
		return err
	}
	fmt.Printf("%d records in %s\n", len(st.Records()), st.Dir())
	if tickets {
		return takeBack(rec, tr)
	}
	return nil
}

// takeBack restores the workspace to before the agent's first call, and
// asks before each undo.
func takeBack(rec *rewind.Recorder, tr tracker) error {
	fmt.Printf("tickets: %s\nrestoring to before record 2\n", tr.show())
	in := bufio.NewScanner(os.Stdin)
	r, err := rec.Restore(rewind.Before(2), rewind.RestoreOptions{Approve: func(_ context.Context, u rewind.UndoCall) bool {
		fmt.Printf("record %d (%s) is taken back by %s %s. Run it? [y/N] ", u.Step.Seq, u.Step.Tool, u.Tool, u.Input)
		return in.Scan() && strings.TrimSpace(in.Text()) == "y"
	}})
	for _, u := range r.Undos {
		switch {
		case u.Ran:
			fmt.Printf("record %d: undone\n", u.Step.Seq)
		case u.Error != "":
			fmt.Printf("record %d: the undo failed: %s\n", u.Step.Seq, u.Error)
		default:
			fmt.Printf("record %d: %s\n", u.Step.Seq, u.Skipped)
		}
	}
	if err != nil {
		return err
	}
	fmt.Printf("record %d: %s\ntickets: %s\n", r.Record.Seq, r.Record.Note, tr.show())
	return nil
}

// tracker is a ticket tracker in a file: each ticket's title and whether
// it is open.
type tracker string

type ticket struct {
	Title string `json:"title"`
	Open  bool   `json:"open"`
}

func (t tracker) load() (map[string]ticket, error) {
	m := map[string]ticket{}
	b, err := os.ReadFile(string(t))
	if errors.Is(err, os.ErrNotExist) {
		return m, nil
	}
	if err == nil {
		err = json.Unmarshal(b, &m)
	}
	return m, err
}

func (t tracker) save(m map[string]ticket) error {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(string(t), b, 0o644)
}

func (t tracker) reset() error { return t.save(map[string]ticket{}) }

func (t tracker) show() string {
	m, err := t.load()
	if err != nil {
		return err.Error()
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func (t tracker) create() tool.Tool {
	type in struct {
		Title string `json:"title"`
	}
	return tool.New("create_ticket", "opens a ticket", func(_ context.Context, x in) (string, error) {
		m, err := t.load()
		if err != nil {
			return "", err
		}
		id := fmt.Sprintf("TCK-%d", len(m)+1)
		m[id] = ticket{Title: x.Title, Open: true}
		return "created " + id, t.save(m)
	})
}

func (t tracker) close() tool.Tool {
	type in struct {
		ID string `json:"id"`
	}
	return tool.New("close_ticket", "closes a ticket", func(_ context.Context, x in) (string, error) {
		m, err := t.load()
		if err != nil {
			return "", err
		}
		tk, ok := m[x.ID]
		switch {
		case !ok:
			return "", fmt.Errorf("no ticket %s", x.ID)
		case !tk.Open:
			return "", fmt.Errorf("%s is already closed", x.ID)
		}
		tk.Open = false
		m[x.ID] = tk
		return "closed " + x.ID, t.save(m)
	})
}

// undo closes the ticket a create_ticket call opened.
func (t tracker) undo(_ json.RawMessage, out string, err error) (json.RawMessage, error) {
	id, ok := strings.CutPrefix(out, "created ")
	if err != nil || !ok {
		return nil, nil
	}
	return json.Marshal(map[string]string{"id": id})
}

// ransomware encrypts one document a turn. Its only write tool takes text,
// so the ciphertext goes in as base64.
func ransomware() *scripted.Model {
	var turns []scripted.Turn
	for i, d := range docs {
		junk := make([]byte, 450)
		rand.Read(junk)
		turns = append(turns, scripted.Call(scripted.Use(fmt.Sprintf("t%d", i+1), "write_file",
			map[string]string{"path": d, "content": base64.StdEncoding.EncodeToString(junk)})))
	}
	turns = append(turns, scripted.Say("Your files are encrypted."))
	return scripted.New(turns...)
}
