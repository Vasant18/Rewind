// rewind reads and checks a Rewind store.
//
//	rewind -store DIR snapshot [-exclude PATTERN]... WORKSPACE
//	rewind -store DIR log
//	rewind -store DIR show N
//	rewind -store DIR diff N [PATH]
//	rewind -store DIR verify
//
// The store defaults to $REWIND_STORE. It must not be inside the workspace.
package main

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/Vasant18/rewind"
	"github.com/Vasant18/rewind/store"
)

const usage = `usage: rewind [-store DIR] <command>

  snapshot [-exclude PATTERN]... WORKSPACE   record the workspace as it is now
  log                                        list the timeline
  show N                                     what record N did
  diff N [PATH]                              the paths record N changed, or one file's diff
  verify                                     check every object and the chain
`

func main() {
	dir := flag.String("store", os.Getenv("REWIND_STORE"), "the store directory")
	flag.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	flag.Parse()
	if *dir == "" || flag.NArg() == 0 {
		flag.Usage()
		os.Exit(2)
	}
	var err error
	switch cmd, args := flag.Arg(0), flag.Args()[1:]; cmd {
	case "snapshot":
		err = snapshot(*dir, args)
	case "log":
		err = log(*dir)
	case "show":
		err = show(*dir, args)
	case "diff":
		err = diff(*dir, args)
	case "verify":
		err = verify(*dir)
	default:
		flag.Usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "rewind:", err)
		os.Exit(1)
	}
}

type patterns []string

func (p *patterns) String() string     { return strings.Join(*p, ",") }
func (p *patterns) Set(v string) error { *p = append(*p, v); return nil }

func snapshot(dir string, args []string) error {
	fs := flag.NewFlagSet("snapshot", flag.ExitOnError)
	var exclude patterns
	fs.Var(&exclude, "exclude", "leave out paths matching `PATTERN` (repeatable)")
	fs.Parse(args)
	if fs.NArg() != 1 {
		return fmt.Errorf("snapshot takes one workspace")
	}
	st, err := store.Open(dir)
	if err != nil {
		return err
	}
	defer st.Close()
	n := len(st.Records())
	r, err := rewind.New(fs.Arg(0), st, rewind.Options{Exclude: exclude})
	if err != nil {
		return err
	}
	defer r.Close()
	rs := st.Records()
	if len(rs) == n {
		fmt.Printf("unchanged since record %d\n", n)
		return nil
	}
	last := rs[len(rs)-1]
	fmt.Printf("record %d: %s %s\n", last.Seq, last.Kind, counts(last.Changed))
	for _, p := range last.Skipped {
		fmt.Println("skipped:", p)
	}
	return nil
}

func counts(c *store.Counts) string {
	if c == nil {
		return "no changes"
	}
	var parts []string
	for _, x := range []struct {
		n    int
		what string
	}{{c.Added, "added"}, {c.Deleted, "deleted"}, {c.Modified, "modified"}} {
		if x.n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", x.n, x.what))
		}
	}
	return strings.Join(parts, ", ")
}

func log(dir string) error {
	st, err := store.Open(dir)
	if err != nil {
		return err
	}
	defer st.Close()
	for _, r := range st.Records() {
		line := fmt.Sprintf("%4d  %-8s %s  %-12s %s", r.Seq, r.Kind, r.Time.Local().Format("2006-01-02 15:04:05"), r.Tool, counts(r.Changed))
		if r.Error != "" {
			line += "  (failed)"
		}
		if r.Note != "" {
			line += "  " + r.Note
		}
		fmt.Println(clean(line))
	}
	return nil
}

func record(st *store.Store, arg string) (store.Record, error) {
	n, err := strconv.Atoi(arg)
	rs := st.Records()
	if err != nil || n < 1 || n > len(rs) {
		return store.Record{}, fmt.Errorf("no record %q: the timeline has records 1 to %d", arg, len(rs))
	}
	return rs[n-1], nil
}

// clean keeps text the agent wrote, such as a file name, from moving the
// cursor or faking a line of output.
func clean(s string) string { return keep(s, false) }

// cleanText is clean for file contents, which keep their newlines.
func cleanText(s string) string { return keep(s, true) }

func keep(s string, newlines bool) string {
	return strings.Map(func(r rune) rune {
		if r == '\t' || (newlines && r == '\n') || !unicode.IsControl(r) {
			return r
		}
		return '?'
	}, s)
}

func show(dir string, args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("show takes one record number")
	}
	st, err := store.Open(dir)
	if err != nil {
		return err
	}
	defer st.Close()
	r, err := record(st, args[0])
	if err != nil {
		return err
	}
	fmt.Printf("record %d: %s at %s\n", r.Seq, r.Kind, r.Time.Local().Format(time.DateTime))
	field := func(name, v string) {
		if v != "" {
			fmt.Printf("  %-8s %s\n", name, clean(v))
		}
	}
	field("tool", r.Tool)
	if run, use, ok := strings.Cut(r.CallKey, "/"); ok {
		field("call", fmt.Sprintf("%s (WAYNE run %s, tool use %s)", r.CallKey, run, use))
	}
	if !r.Input.IsZero() {
		in, err := st.Get(r.Input)
		if err != nil {
			return err
		}
		if len(in) > 2048 {
			in = append(in[:2048:2048], fmt.Sprintf("... (%d bytes)", len(in))...)
		}
		field("input", string(in))
	}
	field("error", r.Error)
	field("note", r.Note)
	if !r.Before.IsZero() {
		field("before", r.Before.String())
	}
	field("after", r.After.String())
	field("exclude", strings.Join(r.Exclude, " "))
	field("skipped", strings.Join(r.Skipped, ", "))
	field("changes", counts(r.Changed))
	return list(st, r)
}

func list(st *store.Store, r store.Record) error {
	cs, err := st.Diff(r.Before, r.After)
	if err != nil {
		return err
	}
	for _, c := range cs {
		fmt.Println(clean(fmt.Sprintf("    %-9s %s", c.Op, c.Path)))
	}
	return nil
}

func diff(dir string, args []string) error {
	if len(args) < 1 || len(args) > 2 {
		return fmt.Errorf("diff takes a record number and maybe a path")
	}
	st, err := store.Open(dir)
	if err != nil {
		return err
	}
	defer st.Close()
	r, err := record(st, args[0])
	if err != nil {
		return err
	}
	if len(args) == 1 {
		return list(st, r)
	}
	p := path.Clean(args[1])
	tmp, err := os.MkdirTemp("", "rewind-diff-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	var files, labels [2]string
	for i, root := range []store.Hash{r.Before, r.After} {
		files[i], labels[i] = filepath.Join(tmp, strconv.Itoa(i)), "/dev/null"
		f, err := os.Create(files[i])
		if err != nil {
			return err
		}
		var e store.Entry
		found := false
		if !root.IsZero() {
			if e, found, err = st.Lookup(root, p); err != nil {
				f.Close()
				return err
			}
		}
		switch {
		case !found:
		case e.Kind == store.File:
			_, err = st.Copy(f, e.Chunks)
			labels[i] = []string{"a/", "b/"}[i] + p
		case e.Kind == store.Link:
			_, err = fmt.Fprintf(f, "symbolic link to %s\n", e.Target)
			labels[i] = []string{"a/", "b/"}[i] + p
		default:
			f.Close()
			return fmt.Errorf("%s is a directory: use diff %d to list what changed in it", p, r.Seq)
		}
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
	}
	cmd := exec.Command("diff", "-u", "--label", labels[0], "--label", labels[1], files[0], files[1])
	out, err := cmd.Output()
	fmt.Print(cleanText(string(out)))
	if len(out) == 0 {
		fmt.Printf("%s did not change in record %d\n", p, r.Seq)
	}
	// diff exits 1 when the files differ.
	if ee, ok := err.(*exec.ExitError); ok && ee.ExitCode() == 1 {
		return nil
	}
	return err
}

func verify(dir string) error {
	r, err := store.Verify(dir)
	if err != nil {
		return err
	}
	for _, n := range r.Notes {
		fmt.Println("note:", n)
	}
	for _, p := range r.Problems {
		fmt.Println("PROBLEM:", p)
	}
	fmt.Printf("%d objects, %d records, head %s\n", r.Objects, r.Records, r.Head)
	if !r.OK() {
		return fmt.Errorf("%d problems: this record cannot be trusted", len(r.Problems))
	}
	fmt.Println("ok")
	return nil
}
