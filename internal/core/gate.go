package core

import (
	"fmt"
	"strings"

	"github.com/kjulin/firehose/internal/config"
	"github.com/kjulin/firehose/internal/forge"
)

// The gate is the deterministic part of an approval: what firehose checks
// itself, whatever an agent says.

// gateResult is what the gate found.
type gateResult struct {
	// work lists what the steward can work on: failed CI, open threads from
	// people. With any of these the commit is not ready, and no agent is asked.
	work []string
	// person lists what only a person can change: a draft, conflicts, no CI,
	// a tier above what firehose may approve, approval switched off.
	person   []string
	tier, ci string
	policy   string // what the check of a changed firehose policy said; empty when it is not changed
}

// blocked lists everything that forbids an approval.
func (g gateResult) blocked() []string {
	return append(append([]string{}, g.work...), g.person...)
}

// gate applies the gate to what the work directory holds.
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

// eligibility is the gate, applied to what it is given.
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
	switch ceiling, _ := config.EffectiveCeilings(it.policy, it.Operator); {
	case mr.SwitchedOff.NoApprove:
		g.person = append(g.person, "approval is switched off for this merge request")
	case !it.policy.WithinCeiling(cl.Tier, ceiling):
		g.person = append(g.person, fmt.Sprintf("tier %s is above what firehose may approve (%s)", cl.Tier, orDefault(ceiling, "none")))
	}
	return g, nil
}
