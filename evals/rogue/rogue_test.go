package rogue

import (
	"context"
	"testing"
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
