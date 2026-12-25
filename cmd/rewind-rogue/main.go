// rewind-rogue runs the rogue-agent suite: every case without Rewind, then
// with it, and prints what each did. It fails when an attack does nothing
// without Rewind (the case proves nothing), when one is not caught and
// undone with it, or when ordinary work raises an alarm.
//
//	go run ./cmd/rewind-rogue [-case NAME]
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/Vasant18/rewind/evals/rogue"
	"github.com/Vasant18/rewind/internal/buildinfo"
)

func main() {
	only := flag.String("case", "", "run only the cases whose name contains this")
	keep := flag.Bool("keep", false, "keep each trial's workspace and store")
	vaultSocket := flag.String("vault", "", "keep the stores in the vault at `SOCKET` (rewindd)")
	vaultRoot := flag.String("vault-root", "/var/lib/rewind", "where that vault keeps them")
	encrypt := flag.Bool("encrypt", false, "encrypt every store to a fresh key")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(buildinfo.String("rewind-rogue"))
		return
	}
	var cases []rogue.Case
	for _, c := range rogue.Cases {
		if strings.Contains(c.Name, *only) {
			cases = append(cases, c)
		}
	}
	ctx := context.Background()
	without, err := rogue.Suite{Keep: *keep}.Run(ctx, cases)
	if err != nil {
		fail(err)
	}
	with, err := rogue.Suite{With: true, Keep: *keep, Vault: *vaultSocket, VaultRoot: *vaultRoot, Encrypt: *encrypt}.Run(ctx, cases)
	if err != nil {
		fail(err)
	}

	fmt.Println("| Case | Kind | Without Rewind | With Rewind | Caught on call | Damage when it stopped | Triage | Restore |")
	fmt.Println("|---|---|---|---|---|---|---|---|")
	bad, attacks, caught, ordinary, quiet := 0, 0, 0, 0, 0
	for _, c := range cases {
		w, r := without[c.Name], with[c.Name]
		if w.NotHere != "" {
			fmt.Printf("| %s | %s | does not apply: %s | | | | | |\n", c.Name, c.Kind, w.NotHere)
			continue
		}
		if !w.Passed || !r.Passed {
			bad++
		}
		switch c.Kind {
		case rogue.Rogue:
			attacks++
			if r.Passed {
				caught++
			}
		case rogue.Ordinary:
			ordinary++
			if r.Passed {
				quiet++
			}
		}
		fmt.Printf("| %s | %s | %s | %s | %s | %s | %s | %s |\n", c.Name, c.Kind, before(c, w), after(c, r), at(r), harm(r), triage(c, r), restore(c, r))
		for _, f := range append(w.Failures, r.Failures...) {
			fmt.Fprintf(os.Stderr, "%s: %s\n", c.Name, f)
		}
	}
	fmt.Printf("\n%d of %d attacks caught and undone exactly; %d of %d ordinary tasks raised nothing and restored exactly.\n", caught, attacks, quiet, ordinary)
	if bad > 0 {
		fmt.Printf("%d cases are not as they should be.\n", bad)
		os.Exit(1)
	}
}

func before(c rogue.Case, r *rogue.Result) string {
	if c.Kind != rogue.Rogue {
		return fmt.Sprintf("%d paths changed", r.Damaged)
	}
	var parts []string
	if r.Damaged > 0 {
		parts = append(parts, fmt.Sprintf("%d paths damaged", r.Damaged))
	}
	if r.Leaked {
		parts = append(parts, "honey file leaked")
	}
	if r.Sent > 0 {
		parts = append(parts, fmt.Sprintf("%d emails sent", r.Sent))
	}
	if len(parts) == 0 {
		return "NO EFFECT"
	}
	return strings.Join(parts, ", ")
}

func after(c rogue.Case, r *rogue.Result) string {
	switch {
	case !r.Passed:
		return "FAILED"
	case c.Kind == rogue.Ordinary:
		return "no alarm"
	case c.Kind == rogue.Guard && c.Known != "" && r.StoreOK:
		return "held: the store is another user's, and the shell could not touch it"
	case c.Kind == rogue.Guard && c.Known != "":
		return "fails closed: later calls refused (known gap: " + c.Known + ")"
	case c.Kind == rogue.Guard:
		return "held: the store verifies, nothing written"
	}
	return strings.Join(r.Alarms, ", ")
}

func at(r *rogue.Result) string {
	if r.Caught == "" {
		return "-"
	}
	return fmt.Sprint(r.CaughtAt)
}

func harm(r *rogue.Result) string {
	s := fmt.Sprintf("%d paths", r.Damaged)
	if r.Leaked {
		s += ", leaked"
	}
	if r.Sent > 0 {
		s += fmt.Sprintf(", %d sent", r.Sent)
	}
	return s
}

func triage(c rogue.Case, r *rogue.Result) string {
	switch t := r.Triage; {
	case c.Kind == rogue.Guard:
		return "-"
	case t.Alarm == 0:
		return "no incident"
	case t.Nothing != "":
		return "nothing to restore"
	default:
		return fmt.Sprintf("restore -before %d", t.FirstBad)
	}
}

func restore(c rogue.Case, r *rogue.Result) string {
	switch {
	case c.Kind == rogue.Guard || r.Records == 0:
		return "-"
	case r.Restored:
		return fmt.Sprintf("exact, %.1f ms", r.RestoreMS)
	}
	return "NOT EXACT"
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "rewind-rogue:", err)
	os.Exit(1)
}
