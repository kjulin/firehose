package core

import (
	"fmt"
	"strings"

	"github.com/kjulin/firehose/internal/classify"
	"github.com/kjulin/firehose/internal/config"
	"github.com/kjulin/firehose/internal/roles"
	"github.com/kjulin/firehose/internal/runner"
)

// classify sets the risk tier. The rules are evaluated on every run; the
// classifier agent is asked once per commit and can only raise what the rules
// say. It writes the tier and why, and what the policy allows at that tier.
func (it *iteration) classify() *end {
	ev := it.Events
	var mr mrRec
	var hist historyRec
	if err := it.work.must(fileMR, &mr); err != nil {
		return it.fail(err)
	}
	if err := it.work.must(fileHistory, &hist); err != nil {
		return it.fail(err)
	}
	df, facts, err := it.facts(mr.change(), mr.BaseSHA)
	if err != nil {
		return it.fail(err)
	}
	res, err := classify.Evaluate(it.policy, facts)
	if err != nil {
		return it.fail(err)
	}
	cl := classifyRec{Tier: res.Tier, Tiers: it.policy.Tiers, Rules: []RuleHit{}, AgentPass: hist.AgentPass}
	var hits []string
	for _, f := range res.Fired {
		cl.Rules = append(cl.Rules, RuleHit{ID: f.ID, Tier: f.Tier, Reason: f.Reason})
		hits = append(hits, fmt.Sprintf("%s (%s)", f.ID, f.Tier))
	}
	ev.Infof("classify", "rules: %s", strings.Join(hits, ", "))
	// The agent sees what the rules said, and what each tier allows.
	if err = it.work.put(fileClassify, cl); err != nil {
		return it.fail(err)
	}
	if err = it.work.put(filePolicy, it.allowed(cl.Tier, hist)); err != nil {
		return it.fail(err)
	}

	if it.policy.Classifier.AgentPass {
		if cl.AgentPass == nil {
			var answer roles.ClassifierResult
			if esc, err := it.agent(runner.RoleClassifier, "classify", roles.ClassifierSchema(it.policy.Tiers), &answer); err != nil {
				return it.fail(err)
			} else if esc != "" {
				return it.needsPerson(esc)
			}
			cl.AgentPass = &AgentPass{Tier: answer.Tier, Reasons: answer.Reasons}
		}
		raised := it.policy.Raise(cl.Tier, cl.AgentPass.Tier)
		if raised != cl.Tier {
			ev.Infof("classify", "agent pass: raised to %s: %s", raised, oneLine(strings.Join(cl.AgentPass.Reasons, "; ")))
		} else {
			ev.Infof("classify", "agent pass: no change")
			cl.AgentPass.Reasons = nil
		}
		cl.Tier = raised
	}
	ev.Infof("classify", "tier %s", cl.Tier)

	// A merge request that changes the policy is checked against it.
	if cl.Policy, err = it.checkPolicyChange(df, it.head); err != nil {
		return it.fail(err)
	}
	if pc := cl.Policy; pc != nil {
		ev.Infof("policy", "%s", pc.Summary)
		for _, f := range pc.Failures {
			ev.Infof("policy", "  %s", oneLine(f))
		}
	}

	if err = it.work.put(fileClassify, cl); err != nil {
		return it.fail(err)
	}
	if err = it.work.put(filePolicy, it.allowed(cl.Tier, hist)); err != nil {
		return it.fail(err)
	}
	return it.checkpoint()
}

// allowed is what the policy and the operator allow on a merge request of tier.
func (it *iteration) allowed(tier string, hist historyRec) policyRec {
	approve, merge := config.EffectiveCeilings(it.policy, it.Operator)
	paths := it.policy.Agents.Steward.Paths
	return policyRec{
		Tier: tier, Tiers: it.policy.Tiers, ApproveCeiling: approve, MergeCeiling: merge,
		FixRoundsUsed: hist.FixRoundsUsed, FixRoundsMax: it.policy.MaxEditRounds(),
		StewardMayEdit:     orEmpty(paths.Allow),
		StewardMayNotEdit:  append(append([]string{}, paths.Deny...), it.policy.ProtectedGlobs()...),
		ApprovalNeedsGreen: it.policy.RequireCIGreen(),
	}
}
