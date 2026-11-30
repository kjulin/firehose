package core

import (
	"fmt"
	"strings"
	"time"

	"github.com/kjulin/firehose/internal/forge"
)

// awaitCI waits until CI on the head commit has finished. It reads the merge
// request once per poll, so the wait also ends when someone pushes, closes
// the merge request or switches firehose off; and when it is over, the work
// directory holds the merge request as the approver and the steward should
// see it.
func (it *iteration) awaitCI() *end {
	it.status(forge.StatusPending, "waiting for CI")
	timeout := time.Duration(it.policy.CITimeout)
	deadline := time.Now().Add(timeout)
	for waiting := false; ; waiting = true {
		_, ci, e := it.live()
		if e != nil {
			return e
		}
		if ci.State != string(forge.CIRunning) {
			it.Events.Infof("ci", "%s", ci.outcome(it.head))
			return nil
		}
		if !waiting {
			it.Events.Infof("ci", "%s running, waiting", ci.name())
		}
		if time.Now().After(deadline) {
			return it.fail(fmt.Errorf("CI did not finish within %s", timeout))
		}
		select {
		case <-it.ctx.Done():
			return it.fail(it.ctx.Err())
		case <-time.After(it.PollInterval):
		}
	}
}

// outcome is the line in the log for CI that has finished.
func (ci ciRec) outcome(head string) string {
	switch ci.State {
	case string(forge.CIGreen):
		return ci.name() + " passed"
	case string(forge.CIRed):
		var names []string
		for _, j := range ci.FailedJobs {
			names = append(names, j.Name)
		}
		return ci.name() + " failed" + prefixIf(": ", strings.Join(names, ", "))
	}
	return "no pipeline for " + short(head)
}

// name is how a CI result is called in the log: GitLab has one pipeline with
// a number, GitHub a set of checks.
func (ci ciRec) name() string {
	if ci.Pipeline == "" {
		return "checks"
	}
	return "pipeline " + ci.Pipeline
}
