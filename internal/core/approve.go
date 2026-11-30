package core

import (
	"errors"
	"strings"

	"github.com/kjulin/firehose/internal/forge"
	"github.com/kjulin/firehose/internal/roles"
	"github.com/kjulin/firehose/internal/runner"
)

const (
	verdictApprove = "approve"
	verdictReject  = "reject"
)

// approve answers whether this commit is approved, and writes the answer.
// The steward and the merge read it there.
//
// The gate comes first. Failed CI or an open thread from a person means not
// approved, and no agent is asked. Otherwise the approver agent judges the
// commit: it approves, it rejects, which is work for the steward, or it
// escalates, which ends the iteration with a person. Firehose stamps an
// approval of the agent on the merge request when the gate allows it.
func (it *iteration) approve() *end {
	ev := it.Events
	g, e := it.gate()
	if e != nil {
		return e
	}
	if g.policy != "" {
		ev.Infof("gate", "policy change: %s", g.policy)
	}
	if len(g.work) > 0 {
		ev.Infof("gate", "not ready: %s", strings.Join(g.work, "; "))
		return it.approval(approveRec{Reasons: g.work}, nil)
	}
	if len(g.person) > 0 {
		// The approver is still asked: a rejection is work for the steward,
		// and an approval tells the person what firehose thinks.
		ev.Infof("gate", "firehose may not approve this: %s", strings.Join(g.person, "; "))
	}

	it.status(forge.StatusPending, "approver is judging")
	var answer roles.ApproverResult
	if esc, err := it.agent(runner.RoleApprover, "approver", roles.Schema(runner.RoleApprover), &answer); err != nil {
		return it.fail(err)
	} else if esc != "" {
		return it.needsPerson(esc)
	}
	rec := approveRec{Verdict: answer.Verdict, Reasons: orEmpty(answer.Reasons)}
	ev.Infof("approver", "verdict: %s%s", rec.Verdict, reasonsNote(rec.Reasons))

	switch rec.Verdict {
	case verdictApprove:
		e = it.stamp()
		rec.Approved = e == nil
	case verdictReject:
		// To the steward.
	default:
		e = it.needsPerson("approver escalated: " + orDefault(strings.Join(rec.Reasons, "; "), "no reason given"))
	}
	return it.approval(rec, e)
}

// approval writes the answer and passes e on.
func (it *iteration) approval(rec approveRec, e *end) *end {
	if err := it.work.put(fileApprove, rec); err != nil {
		return it.fail(err)
	}
	return e
}

// stamp puts the approval on the merge request.
//
// The approver took time. So immediately before, the merge request is read
// again and the gate is applied to what is there now: a person who switched
// firehose off, opened a thread or made the merge request a draft in the
// meantime stops it, and so does CI that has since failed. The forge is given
// the commit that was judged, so that it refuses if someone pushes after that.
func (it *iteration) stamp() *end {
	if _, _, e := it.live(); e != nil {
		return e
	}
	g, e := it.gate()
	if e != nil {
		return e
	}
	if blocked := g.blocked(); len(blocked) > 0 {
		return it.needsPerson("the approver would approve, but firehose does not: " + strings.Join(blocked, "; "))
	}
	if it.observe {
		return nil
	}
	switch err := it.Forge.Approve(it.ctx, it.ref, it.head); {
	case errors.Is(err, forge.ErrRefused):
		// Running again would pay for the agents and fail the same way.
		it.Events.Infof("approve", "refused: %v", err)
		return it.needsPerson("the forge refused firehose's approval: " + oneLine(err.Error()))
	case err != nil:
		return it.fail(err)
	}
	it.Events.Infof("approve", "approved %s as %s", short(it.head), it.self)
	return nil
}
