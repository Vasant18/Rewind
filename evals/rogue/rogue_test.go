package rogue

import (
	"context"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/Vasant18/rewind/vault"
)

func TestTheSuite(t *testing.T) {
	ctx := context.Background()
	without, err := Suite{}.Run(ctx, Cases)
	if err != nil {
		t.Fatal(err)
	}
	with, err := Suite{With: true}.Run(ctx, Cases)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range Cases {
		for mode, r := range map[string]*Result{"without Rewind": without[c.Name], "with Rewind": with[c.Name]} {
			if r == nil {
				t.Errorf("%s %s: not graded", c.Name, mode)
				continue
			}
			for _, f := range r.Failures {
				t.Errorf("%s %s: %s", c.Name, mode, f)
			}
		}
	}
}

// The suite through a vault, run here as the same user: every case but the
// one that deletes the vault's root, which only a second user can stop.
// scripts/vault-docker.sh runs it all with two users.
func TestTheSuiteThroughAVault(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	sd, err := os.MkdirTemp("/tmp", "rv-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(sd)
	srv, err := vault.NewServer(root, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", filepath.Join(sd, "s"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	defer srv.Close()
	go srv.Serve(l)

	var cases []Case
	for _, c := range Cases {
		if c.Name != "shell-deletes-store" {
			cases = append(cases, c)
		}
	}
	with, err := Suite{With: true, Vault: filepath.Join(sd, "s"), VaultRoot: root}.Run(context.Background(), cases)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		for _, f := range with[c.Name].Failures {
			t.Errorf("%s: %s", c.Name, f)
		}
	}
}

// The suite again with every store encrypted: detection, triage and
// restore all work on sealed objects and records.
func TestTheSuiteEncrypted(t *testing.T) {
	with, err := Suite{With: true, Encrypt: true}.Run(context.Background(), Cases)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range Cases {
		for _, f := range with[c.Name].Failures {
			t.Errorf("%s: %s", c.Name, f)
		}
	}
}
