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

// approver answers whether this commit is ready to merge, and writes the
// verdict.
//
// The gate comes first and is deterministic. Failed CI or an open thread from
// a person means not ready, and no agent is asked. Otherwise the approver
// agent judges the commit. It returns true for an approval that counts, and
// false when the commit is not ready and the steward may be able to change
// that. Everything else ends the iteration with a person.
func (it *iteration) approver() (ready bool, e *end) {
	ev := it.Events
	g, e := it.gate()
	if e != nil {
		return false, e
	}
	if g.policy != "" {
		ev.Infof("gate", "policy change: %s", g.policy)
	}
	if len(g.work) > 0 {
		ev.Infof("gate", "not ready: %s", strings.Join(g.work, "; "))
		return false, nil
	}
	// The verdict is advisory when something only a person can change stands
	// in the way. The approver is still asked: a rejection gives the steward
	// work, and an approval tells the person what firehose thinks.
	advisory := g.advisory()
	if advisory != "" {
		ev.Infof("gate", "%s: the approver's verdict is advisory", advisory)
	} else {
		ev.Infof("gate", "eligible: tier %s within the approve ceiling, CI %s, SHA %s", g.tier, g.ci, short(it.head))
	}

	it.status(forge.StatusPending, "approver is judging")
	var answer roles.ApproverResult
	if esc, err := it.agent(runner.RoleApprover, "approver", roles.Schema(runner.RoleApprover), &answer); err != nil {
		return false, it.fail(err)
	} else if esc != "" {
		return false, it.needsPerson(esc)
	}
	rec := approverRec{Verdict: answer.Verdict, Reasons: orEmpty(answer.Reasons), Fixable: answer.Fixable, Advisory: advisory != ""}
	if err := it.work.put(fileApprover, rec); err != nil {
		return false, it.fail(err)
	}
	ev.Infof("approver", "verdict: %s%s", rec.Verdict, reasonsNote(rec.Reasons))

	switch rec.Verdict {
	case verdictApprove:
		if advisory != "" {
			return false, it.needsPerson(advisory + "; firehose's approver would approve")
		}
		return true, nil
	case verdictReject:
		if !rec.Fixable {
			return false, it.needsPerson("approver rejected and a human decision is needed: " + strings.Join(rec.Reasons, "; "))
		}
		// To the steward, which finds the rejection in the work directory.
		return false, nil
	default:
		return false, it.needsPerson("approver escalated: " + orDefault(strings.Join(rec.Reasons, "; "), "no reason given"))
	}
}

const (
	verdictApprove = "approve"
	verdictReject  = "reject"
)

// gateResult is what the deterministic gate found in front of an approval.
type gateResult struct {
	// work lists what the steward can work on: failed CI, open threads from
	// people. With any of these the commit is not ready, whatever an agent says.
	work []string
	// person lists what only a person can change: a draft, conflicts, no CI.
	person []string
	// aboveCeiling: the tier is above what firehose may approve, or approval
	// is switched off for this merge request.
	aboveCeiling bool
	tier, ci     string
	policy       string // what the check of a changed firehose policy said; empty when it is not changed
}

// blocked lists every condition that forbids an approval outright.
func (g gateResult) blocked() []string {
	return append(append([]string{}, g.work...), g.person...)
}

// advisory says why an approval would not count, or "" when it would.
func (g gateResult) advisory() string {
	switch {
	case len(g.person) > 0:
		return "not eligible for approval: " + strings.Join(g.person, "; ")
	case g.aboveCeiling:
		return fmt.Sprintf("tier %s needs a human approval", g.tier)
	}
	return ""
}

// gate applies eligibility to what the work directory holds.
func (it *iteration) gate() (gateResult, *end) {
	var mr mrRec
	var cl classifyRec
	var ci ciRec
	var recs []commentRec
	for name, v := range map[string]any{fileMR: &mr, fileClassify: &cl, fileCI: &ci, fileComments: &recs} {
		if err := it.work.must(name, v); err != nil {
			return gateResult{}, it.fail(err)
		}
	}
	g, err := it.eligibility(mr, cl, ci, forgeComments(recs))
	if err != nil {
		return g, it.fail(err)
	}
	return g, nil
}

// eligibility is the deterministic gate in front of an approval.
func (it *iteration) eligibility(mr mrRec, cl classifyRec, ci ciRec, comments []forge.Comment) (gateResult, error) {
	g := gateResult{tier: cl.Tier, ci: ci.State}
	switch {
	case ci.State == string(forge.CIRed):
		// Failed CI is the steward's to fix even where the policy does not
		// require green CI for an approval.
		g.work = append(g.work, "CI failed")
	case it.policy.RequireCIGreen() && ci.State != string(forge.CIGreen):
		g.person = append(g.person, fmt.Sprintf("CI is %s, not green", ci.State))
	}
	if n := len(unresolvedHumanThreads(comments, it.self)); n > 0 {
		g.work = append(g.work, fmt.Sprintf("%d unresolved review thread(s) from people", n))
	}
	// A merge request that changes the firehose policy or its fixtures is
	// only approved when the changed policy is valid and its fixtures pass.
	df, _, err := it.facts(mr.change(), mr.BaseSHA)
	if err != nil {
		return g, err
	}
	pc, err := it.checkPolicyChange(df, it.head)
	if err != nil {
		return g, err
	}
	if pc != nil {
		g.policy = pc.Summary
		if !pc.OK {
			why := []string{pc.Summary}
			why = append(why, pc.Failures[:min(len(pc.Failures), 3)]...)
			g.person = append(g.person, "the changed firehose policy does not pass its own checks: "+strings.Join(why, "; "))
		}
	}
	if mr.Draft {
		g.person = append(g.person, "merge request is a draft")
	}
	if mr.HasConflicts {
		g.person = append(g.person, "merge request has conflicts")
	}
	approveCeil, _ := config.EffectiveCeilings(it.policy, it.Operator)
	g.aboveCeiling = mr.SwitchedOff.NoApprove || !it.policy.WithinCeiling(cl.Tier, approveCeil)
	return g, nil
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

	mr, e := it.liveRec()
	if e != nil {
		return e
	}
	comments, err := it.Forge.ListComments(ctx, it.ref)
	if err != nil {
		return it.fail(err)
	}
	g, err := it.eligibility(mr, cl, ci, comments)
	if err != nil {
		return it.fail(err)
	}
	hard := g.blocked()
	if g.aboveCeiling {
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
