package core

import (
	"fmt"
	"strings"
	"time"

	"github.com/kjulin/firehose/internal/forge"
)

// awaitCI waits until CI on the head commit has finished and writes its
// result. CI takes time, so it then writes the merge request and its
// comments again, as they are now: that is what the approver and the steward
// work from.
func (it *iteration) awaitCI() *end {
	it.status(forge.StatusPending, "waiting for CI")
	ci, e := it.waitCI()
	if e != nil {
		return e
	}
	mr, e := it.liveRec()
	if e != nil {
		return e
	}
	comments, err := it.Forge.ListComments(it.ctx, it.ref)
	if err != nil {
		return it.fail(err)
	}
	for name, content := range map[string]any{
		fileCI: newCIRec(ci), fileMR: mr, fileComments: newCommentRecs(comments, it.self),
	} {
		if err := it.work.put(name, content); err != nil {
			return it.fail(err)
		}
	}
	return nil
}

// waitCI blocks until the pipeline for the head SHA reaches a final state.
func (it *iteration) waitCI() (forge.CIStatus, *end) {
	ctx, ev := it.ctx, it.Events
	grace := it.NoneGrace
	if grace == 0 {
		grace = 30 * time.Second
	}
	deadline := time.Now().Add(time.Duration(it.policy.CITimeout))
	announced := false
	for {
		ci, err := it.Forge.CIStatus(ctx, it.ref, it.head)
		if err != nil {
			return ci, it.fail(err)
		}
		switch ci.State {
		case forge.CIGreen:
			ev.Infof("ci", "%s passed", ciName(ci))
			return ci, nil
		case forge.CIRed:
			var names []string
			for _, j := range ci.FailedJobs {
				names = append(names, j.Name)
			}
			ev.Infof("ci", "%s failed%s", ciName(ci), orDefault(prefixIf(": ", strings.Join(names, ", ")), ""))
			return ci, nil
		case forge.CINone:
			// A pipeline can take a moment to appear after a push.
			if time.Since(it.started) >= grace {
				ev.Infof("ci", "no pipeline for %s", short(it.head))
				return ci, nil
			}
		case forge.CIRunning:
			if !announced {
				ev.Infof("ci", "%s running, waiting", ciName(ci))
				announced = true
			}
		}
		if time.Now().After(deadline) {
			return ci, it.fail(fmt.Errorf("CI did not finish within %s", time.Duration(it.policy.CITimeout)))
		}
		select {
		case <-ctx.Done():
			return ci, it.fail(ctx.Err())
		case <-time.After(it.PollInterval):
		}
		live, err := it.Forge.GetChange(ctx, it.ref)
		if err != nil {
			return ci, it.fail(err)
		}
		if live.HeadSHA != it.head {
			return ci, it.superseded(live.HeadSHA, nil)
		}
	}
}

// ciName is how a CI result is called in the log: GitLab has one pipeline
// with a number, GitHub a set of checks.
func ciName(ci forge.CIStatus) string {
	if ci.PipelineID == "" {
		return "checks"
	}
	return "pipeline " + ci.PipelineID
}
