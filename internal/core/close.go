package core

import "github.com/kjulin/firehose/internal/forge"

// close ends an iteration, however it ended. It is the only place that
// records a result: the status comment on the merge request, the comment
// that asks for a person, the status line on the commit, the run directory
// and the result line.
//
// Two kinds of iteration leave no comment. One that preflight turned away
// (not open, not enabled) has no work directory. One that was superseded was
// for a commit that is no longer the head; the run on the new head records.
func (it *iteration) close(e *end) (Outcome, error) {
	out := Outcome{SHA: it.head, Result: e.result, Reason: e.reason, NewSHA: e.newSHA}
	err := e.err
	if err == nil && it.work != nil && out.Result != Superseded {
		if err = it.record(out); err == nil && out.Result == Escalated {
			err = it.askForPerson(out, e.detail)
		}
	}
	// The CI result the run ended with. A run that ended while CI was still
	// running did not depend on its result.
	var ci ciRec
	if it.work != nil {
		if ok, _ := it.work.get(fileCI, &ci); ok && ci.State != string(forge.CIRunning) {
			out.CI = ci.State
		}
	}
	it.finalStatus(out, err)
	if it.run != nil {
		keep := it.KeepRun || err != nil
		if keep {
			out.RunDir = it.run.Root
		}
		it.run.Close(keep)
	}
	if err != nil {
		return out, err
	}
	out.Observe = it.observe && out.Result != Skipped && out.Result != Escalated && out.Result != Superseded
	msg := string(out.Result)
	if out.Observe && it.DryRun {
		msg = "DRY RUN  would be " + msg
	} else if out.Observe {
		msg = "OBSERVE  would be " + msg
	} else if it.DryRun {
		msg = "DRY RUN  " + msg
	}
	if out.Reason != "" {
		msg += "  " + out.Reason
	}
	it.Events.Result(msg, map[string]any{"result": out.Result, "observe": out.Observe, "sha": out.SHA, "new_sha": out.NewSHA})
	return out, nil
}
