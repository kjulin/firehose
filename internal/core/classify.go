package core

import (
	"fmt"
	"strings"

	"github.com/kjulin/firehose/internal/classify"
	"github.com/kjulin/firehose/internal/forge"
	"github.com/kjulin/firehose/internal/roles"
	"github.com/kjulin/firehose/internal/runner"
)

// classify sets the risk tier, in two steps: the rules of the policy decide
// it, and the classifier agent, where the policy asks for one, may raise it.
// The tier is written after each step: the agent reads what the rules said,
// and the later stages read the tier that holds.
func (it *iteration) classify() *end {
	it.status(forge.StatusPending, "classifying")
	cl, err := it.byRules()
	if err != nil {
		return it.fail(err)
	}
	if err := it.work.put(fileClassify, cl); err != nil {
		return it.fail(err)
	}
	if it.policy.Classifier.AgentPass {
		if e := it.agentMayRaise(&cl); e != nil {
			return e
		}
		if err := it.work.put(fileClassify, cl); err != nil {
			return it.fail(err)
		}
	}
	it.Events.Infof("classify", "tier %s", cl.Tier)
	return nil
}

// byRules evaluates the rules of the policy on the facts of the diff. The
// highest tier that fires wins.
func (it *iteration) byRules() (classifyRec, error) {
	var mr mrRec
	if err := it.work.must(fileMR, &mr); err != nil {
		return classifyRec{}, err
	}
	_, facts, err := it.facts(mr.change(), mr.BaseSHA)
	if err != nil {
		return classifyRec{}, err
	}
	res, err := classify.Evaluate(it.policy, facts)
	if err != nil {
		return classifyRec{}, err
	}
	cl := classifyRec{Tier: res.Tier, Rules: []RuleHit{}}
	var hits []string
	for _, f := range res.Fired {
		cl.Rules = append(cl.Rules, RuleHit{ID: f.ID, Tier: f.Tier, Reason: f.Reason})
		hits = append(hits, fmt.Sprintf("%s (%s)", f.ID, f.Tier))
	}
	it.Events.Infof("classify", "rules: %s", strings.Join(hits, ", "))
	return cl, nil
}

// agentMayRaise asks the classifier agent whether the change is riskier than
// the rules could see. Its answer can raise the tier and never lower it.
func (it *iteration) agentMayRaise(cl *classifyRec) *end {
	var answer roles.ClassifierResult
	if esc, err := it.agent(runner.RoleClassifier, "classify", roles.ClassifierSchema(it.policy.Tiers), &answer); err != nil {
		return it.fail(err)
	} else if esc != "" {
		return it.needsPerson(esc)
	}
	cl.AgentPass = &AgentPass{Tier: answer.Tier, Reasons: answer.Reasons}
	raised := it.policy.Raise(cl.Tier, answer.Tier)
	if raised == cl.Tier {
		it.Events.Infof("classify", "agent pass: no change")
		cl.AgentPass.Reasons = nil
		return nil
	}
	it.Events.Infof("classify", "agent pass: raised to %s: %s", raised, oneLine(strings.Join(answer.Reasons, "; ")))
	cl.Tier = raised
	return nil
}
