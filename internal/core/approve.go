package core

import (
	"errors"
	"fmt"
	"strings"

	"github.com/kjulin/firehose/internal/config"
	"github.com/kjulin/firehose/internal/forge"
	"github.com/kjulin/firehose/internal/roles"
	"github.com/kjulin/firehose/internal/runner"
)

const verdictApprove = "approve"

// approver puts the steward's proposal before the gate and then before the
// approver agent, and writes the verdict. The gate is deterministic: if a
// hard condition fails, no agent is asked. It returns the verdict when the
// pipeline goes on: an approval that counts, or a rejection the steward can
// fix. Everything else ends the iteration with a person.
func (it *iteration) approver() (verdict string, e *end) {
	ev := it.Events
	var mr mrRec
	var cl classifyRec
	var ci ciRec
	var recs []commentRec
	for name, v := range map[string]any{fileMR: &mr, fileClassify: &cl, fileCI: &ci, fileComments: &recs} {
		if err := it.work.must(name, v); err != nil {
			return "", it.fail(err)
		}
	}
	hard, aboveCeiling := it.eligibility(mr, cl, ci, forgeComments(recs))
	if len(hard) > 0 {
		ev.Infof("gate", "not eligible for approval: %s", strings.Join(hard, "; "))
		return "", it.needsPerson("not eligible for approval: " + strings.Join(hard, "; "))
	}
	approveCeil, _ := config.EffectiveCeilings(it.policy, it.Operator)
	if aboveCeiling {
		ev.Infof("gate", "tier %s is above the approve ceiling (%s): the approver's verdict is advisory", cl.Tier, orDefault(approveCeil, "none"))
	} else {
		ev.Infof("gate", "eligible: tier %s within approve ceiling %s, CI %s, SHA %s", cl.Tier, approveCeil, ci.State, short(it.head))
	}

	it.status(forge.StatusPending, "approver is judging")
	var answer roles.ApproverResult
	if esc, err := it.agent(runner.RoleApprover, "approver", roles.Schema(runner.RoleApprover), &answer); err != nil {
		return "", it.fail(err)
	} else if esc != "" {
		return "", it.needsPerson(esc)
	}
	rec := approverRec{Verdict: answer.Verdict, Reasons: orEmpty(answer.Reasons), Fixable: answer.Fixable, Advisory: aboveCeiling}
	if err := it.work.put(fileApprover, rec); err != nil {
		return "", it.fail(err)
	}
	ev.Infof("approver", "verdict: %s%s", rec.Verdict, reasonsNote(rec.Reasons))

	switch rec.Verdict {
	case verdictApprove:
		if aboveCeiling {
			return "", it.needsPerson(fmt.Sprintf("tier %s needs a human approval; firehose's approver would approve", cl.Tier))
		}
		return verdictApprove, nil
	case "reject":
		if !rec.Fixable {
			return "", it.needsPerson("approver rejected and a human decision is needed: " + strings.Join(rec.Reasons, "; "))
		}
		// Back to the steward, which finds the rejection in the work directory.
		return "reject", it.checkpoint()
	default:
		return "", it.needsPerson("approver escalated: " + orDefault(strings.Join(rec.Reasons, "; "), "no reason given"))
	}
}

// eligibility is the deterministic gate in front of the approver. hard lists
// conditions that block approval outright; aboveCeiling means only the tier
// ceiling stands in the way, so the approver may still give an advisory verdict.
func (it *iteration) eligibility(mr mrRec, cl classifyRec, ci ciRec, comments []forge.Comment) (hard []string, aboveCeiling bool) {
	if it.policy.RequireCIGreen() && ci.State != string(forge.CIGreen) {
		hard = append(hard, fmt.Sprintf("CI is %s, not green", ci.State))
	}
	if cl.Policy != nil && !cl.Policy.OK {
		hard = append(hard, "the changed firehose policy does not pass its own checks")
	}
	if mr.Draft {
		hard = append(hard, "merge request is a draft")
	}
	if mr.HasConflicts {
		hard = append(hard, "merge request has conflicts")
	}
	if n := len(unresolvedHumanThreads(comments, it.self)); n > 0 {
		hard = append(hard, fmt.Sprintf("%d unresolved review thread(s) from people", n))
	}
	approveCeil, _ := config.EffectiveCeilings(it.policy, it.Operator)
	aboveCeiling = mr.SwitchedOff.NoApprove || !it.policy.WithinCeiling(cl.Tier, approveCeil)
	return
}

// approveAndMerge stamps the approval and merges when the tier allows it.
//
// The steward and the approver may have run for a long time since the merge
// request was last read. So immediately before, it is read again and the gate
// is applied to what is there now: a person who switched firehose off, opened
// a thread or made the merge request a draft in the meantime stops it. The
// forge is given the expected SHA so that it refuses if someone pushes after
// that.
func (it *iteration) approveAndMerge() *end {
	ctx, ev := it.ctx, it.Events
	var cl classifyRec
	var ci ciRec
	if err := it.work.must(fileClassify, &cl); err != nil {
		return it.fail(err)
	}
	if err := it.work.must(fileCI, &ci); err != nil {
		return it.fail(err)
	}
	_, mergeCeil := config.EffectiveCeilings(it.policy, it.Operator)
	withinMerge := it.policy.WithinCeiling(cl.Tier, mergeCeil)

	if it.observe {
		var mr mrRec
		if err := it.work.must(fileMR, &mr); err != nil {
			return it.fail(err)
		}
		if !mr.SwitchedOff.NoMerge && withinMerge {
			return &end{result: Merged}
		}
		return &end{result: Approved}
	}

	mr, comments, e := it.refresh()
	if e != nil {
		return e
	}
	hard, above := it.eligibility(mr, cl, ci, comments)
	if above {
		hard = append(hard, "approval was switched off for this merge request")
	}
	if len(hard) > 0 {
		return it.needsPerson("not approved, the merge request changed while firehose ran: " + strings.Join(hard, "; "))
	}
	merge := !mr.SwitchedOff.NoMerge && withinMerge

	if err := it.Forge.Approve(ctx, it.ref, it.head); err != nil {
		switch {
		case errors.Is(err, forge.ErrSHAMismatch):
			return it.superseded("", err)
		case errors.Is(err, forge.ErrRefused):
			// A forge may also refuse because the head moved after the check
			// above; that is a superseded run, not something for a person.
			if now, gerr := it.Forge.GetChange(ctx, it.ref); gerr == nil && now.HeadSHA != it.head {
				return it.superseded(now.HeadSHA, err)
			}
			// Running again would pay for the agents and fail the same way.
			ev.Infof("approve", "refused: %v", err)
			return it.needsPerson("the forge refused firehose's approval: " + oneLine(err.Error()))
		}
		return it.fail(err)
	}
	ev.Infof("approve", "approved %s as %s", short(it.head), it.self)
	if !merge {
		ev.Infof("merge", "not merging: tier %s is above the merge ceiling (%s)", cl.Tier, orDefault(mergeCeil, "none"))
		return &end{result: Approved}
	}
	switch err := it.Forge.Merge(ctx, it.ref, it.head); {
	case err == nil:
		ev.Infof("merge", "merged %s (tier %s within merge ceiling %s)", short(it.head), cl.Tier, mergeCeil)
		return &end{result: Merged}
	case errors.Is(err, forge.ErrSHAMismatch):
		// The approval is already on the merge request and cannot be
		// withdrawn here, so this is not a clean Superseded.
		ev.Infof("merge", "approved but not merged: %v", err)
		return it.needsPerson(fmt.Sprintf("approved %s, then the head moved before the merge; the approval is still on the merge request", short(it.head)))
	default:
		ev.Infof("merge", "approved but not merged: %v", err)
		return &end{result: Approved, reason: "merge failed: " + oneLine(err.Error())}
	}
}
