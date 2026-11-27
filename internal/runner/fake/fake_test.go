package fake

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/kjulin/firehose/internal/runner"
)

func TestScript(t *testing.T) {
	dir := t.TempDir()
	boom := errors.New("boom")
	r := &Runner{Script: map[runner.Role][]Response{
		runner.RoleSteward: {
			{
				Output:     map[string]string{"move": "fix"},
				Activities: []runner.Activity{{Kind: "tool", Text: "$ go test ./..."}},
				Do: func(t runner.Task) error {
					return os.WriteFile(filepath.Join(t.Dir, "fixed.txt"), []byte("x"), 0o600)
				},
				Usage: runner.Usage{CostUSD: 0.5},
			},
			{Output: map[string]string{"move": "propose"}},
		},
		runner.RoleApprover: {{Err: boom}},
	}}
	ctx := context.Background()
	act := make(chan runner.Activity, 1)

	res, err := r.Run(ctx, runner.Task{Role: runner.RoleSteward, Dir: dir}, act)
	if err != nil || string(res.Output) != `{"move":"fix"}` || res.Usage.CostUSD != 0.5 {
		t.Fatalf("first: %s %v", res.Output, err)
	}
	if a := <-act; a.Text != "$ go test ./..." {
		t.Errorf("activity: %+v", a)
	}
	if _, err := os.Stat(filepath.Join(dir, "fixed.txt")); err != nil {
		t.Errorf("Do did not run: %v", err)
	}
	for i := 0; i < 2; i++ { // the last response repeats
		res, err = r.Run(ctx, runner.Task{Role: runner.RoleSteward, Dir: dir}, nil)
		if err != nil || string(res.Output) != `{"move":"propose"}` {
			t.Fatalf("repeat %d: %s %v", i, res.Output, err)
		}
	}
	if _, err := r.Run(ctx, runner.Task{Role: runner.RoleApprover}, nil); !errors.Is(err, boom) {
		t.Errorf("scripted error: %v", err)
	}
	if _, err := r.Run(ctx, runner.Task{Role: runner.RoleReviewer}, nil); err == nil {
		t.Error("unscripted role must fail")
	}
	if len(r.Calls) != 5 || len(r.CallsFor(runner.RoleSteward)) != 3 {
		t.Errorf("calls: %d total, %d steward", len(r.Calls), len(r.CallsFor(runner.RoleSteward)))
	}
}

func TestConcurrentRuns(t *testing.T) {
	r := &Runner{Script: map[runner.Role][]Response{runner.RoleReviewer: {{Output: 1}}}}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := r.Run(context.Background(), runner.Task{Role: runner.RoleReviewer}, nil); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if len(r.Calls) != 20 {
		t.Errorf("calls = %d", len(r.Calls))
	}
}
