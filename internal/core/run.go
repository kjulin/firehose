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
//	open -> classify -> review -> wait for CI -> steward -> approver
//
// A stage returns nil to let the next one run, or the end of the iteration.
// The steward ends it by pushing a fix or by asking for a person; only its
// proposal goes on to the approver. The approver ends it too, unless it
// rejects the proposal for something the steward can fix: then the steward
// runs once more, and may fix or ask for a person, but not propose again.
func (it *iteration) pipeline() *end {
	if e := inOrder(it.open, it.classify, it.review, it.awaitCI); e != nil {
		return e
	}
	for {
		move, e := it.steward()
		switch {
		case e != nil:
			return e
		case move == moveFix:
			return it.push()
		}

		verdict, e := it.approver()
		switch {
		case e != nil:
			return e
		case verdict == verdictApprove:
			return it.approveAndMerge()
		}
	}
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
