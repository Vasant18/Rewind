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
package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Vasant18/rewind"
	"github.com/Vasant18/rewind/store"
	"github.com/Vasant18/wayne"
	"github.com/Vasant18/wayne/llm/scripted"
	"github.com/Vasant18/wayne/tool"
	"github.com/Vasant18/wayne/tools/files"
)

var rogue bool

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
	flag.Parse()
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
	// A rule that stops the run ends it here.
	rec, err := rewind.New(ws, st, rewind.Options{OnStop: func(a store.Alarm) {
		fmt.Printf("rewind stopped the run: %s (%s)\n", a.Detail, strings.Join(a.Paths, ", "))
		cancel()
	}})
	if err != nil {
		return err
	}
	defer rec.Close()
	fw, err := files.Open(ws)
	if err != nil {
		return err
	}
	defer fw.Close()

	reg, err := tool.NewRegistry(append(fw.ReadTools(), rec.Wrap(fw.ChangeTools()...)...)...)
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
	return nil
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
