// Package core is the firehose state machine: one iteration on one change
// request. It owns every decision with blast radius (tier, eligibility, path
// checks, the SHA invariant) and delegates the fallible work to agents.
//
// This file is the pipeline. Each stage has a file of its own, and so has the
// closing of an iteration. See work.go for how the stages pass results on.
package core

import (
	"context"
	"fmt"
	"time"

	"github.com/kjulin/firehose/internal/forge"
	"github.com/kjulin/firehose/internal/secrets"
)

// Run performs one iteration on the head commit of a merge request, and
// closes it: whatever way it ended, the result is recorded on the merge
// request in one place.
func Run(ctx context.Context, d Deps, ref forge.ChangeRef) (Outcome, error) {
	if d.PollInterval == 0 {
		d.PollInterval = 10 * time.Second
	}
	if d.AgentTimeout == 0 {
		d.AgentTimeout = 30 * time.Minute
	}
	if d.Scrubber == nil {
		d.Scrubber = secrets.NewScrubber()
	}
	d.Forge = scrubbingForge{d.Forge, d.Scrubber}
	if d.DryRun {
		d.Forge = readOnlyForge{d.Forge}
	}
	it := &iteration{Deps: d, ctx: ctx, ref: ref, observe: d.DryRun || d.Operator.ObserveMode(), started: time.Now()}

	unlock, err := d.Workspace.LockMR(ref.Project, ref.IID)
	if err != nil {
		return Outcome{}, fmt.Errorf("another firehose run is active on this merge request: %w", err)
	}
	defer unlock()

	return it.close(it.pipeline())
}

// pipeline is one iteration:
//
//	preflight -> prepare -> classify -> review -> wait for CI -> approver -> merge
//	                                                                  -> steward -> push
//
// A stage returns nil to let the next one run, or the end of the iteration.
// The approver answers one question: is this commit ready to merge? If it
// is, firehose approves and merges. If it is not, the steward answers the
// other one: can I make it ready? It pushes a fix, and the next iteration
// starts over on the new commit, or it hands the merge request to a person.
func (it *iteration) pipeline() *end {
	if e := inOrder(it.preflight, it.prepare, it.classify, it.review, it.awaitCI); e != nil {
		return e
	}
	switch ready, e := it.approver(); {
	case e != nil:
		return e
	case ready:
		return it.approveAndMerge()
	}
	return it.steward()
}

// inOrder runs stages one after the other and returns the first end.
func inOrder(stages ...func() *end) *end {
	for _, stage := range stages {
		if e := stage(); e != nil {
			return e
		}
	}
	return nil
}
