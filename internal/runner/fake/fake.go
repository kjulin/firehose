// Package fake provides a scripted runner.Runner for tests of the core.
package fake

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/kjulin/firehose/internal/runner"
)

// Response is one scripted answer to a Run call.
type Response struct {
	Output     any                       // marshalled to JSON as Result.Output
	Err        error                     // returned instead of a result
	Activities []runner.Activity         // sent on the activity channel first
	Do         func(t runner.Task) error // run before returning, e.g. to edit files under t.Dir/repo like a steward
	Usage      runner.Usage
}

// Runner answers each Run from Script and records the task it was given.
type Runner struct {
	// Script maps a role to its queue of responses. Each Run pops the front;
	// the last response repeats.
	Script map[runner.Role][]Response
	// Calls are the tasks received so far, in order. Read it only when no Run
	// is in flight, or use CallsFor.
	Calls []runner.Task

	mu sync.Mutex
}

var _ runner.Runner = (*Runner)(nil)

// Name implements runner.Runner.
func (r *Runner) Name() string { return "fake" }

// CallsFor returns a copy of the recorded tasks for role.
func (r *Runner) CallsFor(role runner.Role) []runner.Task {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []runner.Task
	for _, t := range r.Calls {
		if t.Role == role {
			out = append(out, t)
		}
	}
	return out
}

// Run implements runner.Runner.
func (r *Runner) Run(ctx context.Context, t runner.Task, act chan<- runner.Activity) (runner.Result, error) {
	r.mu.Lock()
	r.Calls = append(r.Calls, t)
	q := r.Script[t.Role]
	if len(q) == 0 {
		r.mu.Unlock()
		return runner.Result{}, fmt.Errorf("fake: no response scripted for role %q", t.Role)
	}
	resp := q[0]
	if len(q) > 1 {
		r.Script[t.Role] = q[1:]
	}
	r.mu.Unlock()

	for _, a := range resp.Activities {
		if act == nil {
			break
		}
		select {
		case act <- a:
		case <-ctx.Done():
			return runner.Result{}, ctx.Err()
		}
	}
	if resp.Do != nil {
		if err := resp.Do(t); err != nil {
			return runner.Result{}, err
		}
	}
	if resp.Err != nil {
		return runner.Result{Usage: resp.Usage}, resp.Err
	}
	out, err := json.Marshal(resp.Output)
	if err != nil {
		return runner.Result{}, fmt.Errorf("fake: marshalling output for role %q: %w", t.Role, err)
	}
	return runner.Result{Output: out, Usage: resp.Usage}, nil
}
