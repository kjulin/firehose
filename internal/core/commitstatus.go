package core

import (
	"context"
	"time"

	"github.com/kjulin/firehose/internal/forge"
)

// status shows where the iteration stands in the checks of the head commit.
// It is a convenience for people: a failure to write it never stops the run.
func (it *iteration) status(state forge.StatusState, text string) {
	it.writeStatus(it.ctx, state, text)
}

func (it *iteration) writeStatus(ctx context.Context, state forge.StatusState, text string) {
	if it.work == nil {
		return
	}
	var mr mrRec
	if err := it.work.must(fileMR, &mr); err != nil {
		return
	}
	err := it.Forge.SetStatus(ctx, it.ref, it.head, forge.CommitStatus{State: state, Description: text, URL: mr.URL})
	if err != nil {
		it.Events.Verbosef("firehose", "could not set the commit status: %v", err)
	}
}

// finalStatus replaces the "pending: <stage>" line with the outcome, so that
// no run leaves a stage behind that is no longer happening. It does nothing
// for a run that ended before it had a work directory.
//
// A person is always needed after an escalation and in observe mode; both are
// shown as pending, not as a failure: a red line reads as broken CI and would
// stay red after the person has acted.
func (it *iteration) finalStatus(out Outcome, runErr error) {
	if it.work == nil {
		return
	}
	state, text := forge.StatusSuccess, ""
	observed := it.observe && (out.Result == Pushed || out.Result == Approved || out.Result == Merged)
	switch {
	case runErr != nil:
		state, text = forge.StatusError, "the run failed; see firehose's logs"
	case observed:
		state, text = forge.StatusPending, "observe only, would be "+string(out.Result)+"; waiting for a person"
	case out.Result == Escalated:
		state, text = forge.StatusPending, "waiting for a person: "+out.Reason
	case out.Result == Pushed:
		text = "fix pushed, continues on " + short(out.NewSHA)
	case out.Result == Approved:
		text = "approved"
		if out.Reason != "" {
			text += "; " + out.Reason
		}
	case out.Result == Merged:
		text = "approved and merged"
	case out.Result == Superseded:
		text = out.Reason
	case out.Result == Skipped:
		text = "skipped: " + out.Reason
	default:
		return
	}
	// The run's own context may be cancelled, and that is exactly when the
	// line must not stay at a stage.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(it.ctx), 15*time.Second)
	defer cancel()
	it.writeStatus(ctx, state, text)
}
