package core

import (
	"errors"
	"fmt"
	"io/fs"

	"github.com/kjulin/firehose/internal/classify"
	"github.com/kjulin/firehose/internal/config"
	"github.com/kjulin/firehose/internal/diff"
	"github.com/kjulin/firehose/internal/forge"
)

// The policy of the repository: where it is read from, whether it enables a
// merge request, and the facts its rules are evaluated on.

// loadPolicy reads the policy from the target branch, never from the merge
// request, unless a local file was given.
func (it *iteration) loadPolicy(targetBranch string) *end {
	ev := it.Events
	raw, source := it.LocalPolicy, it.LocalPolicyPath+" (local file, used instead of the target branch)"
	var err error
	if raw == nil {
		source = fmt.Sprintf("%s from %s", config.PolicyFile, targetBranch)
		raw, err = it.repo.ReadFile(it.ctx, "refs/heads/"+targetBranch, config.PolicyFile)
		if errors.Is(err, fs.ErrNotExist) {
			return it.skip(fmt.Sprintf("no %s on %s (use --policy to run with a local policy file)", config.PolicyFile, targetBranch))
		} else if err != nil {
			return it.fail(err)
		}
	}
	if it.policy, err = config.ParsePolicy(raw); err != nil {
		return it.fail(err)
	}
	if err = classify.Validate(it.policy); err != nil {
		return it.fail(fmt.Errorf("policy: %w", err))
	}
	ev.Infof("config", "%s", source)
	if it.DryRun {
		ev.Infof("config", "dry run: nothing is written to the merge request")
	} else if it.observe {
		ev.Infof("config", "observe mode: nothing will be pushed, approved or merged")
	}
	return nil
}

// enabled evaluates the policy's enabled_when on the merge request as it is
// now, and ends the iteration when it is false. It is the one answer to
// whether firehose acts on a merge request, so it is asked again whenever the
// merge request is read again: taking away the label that a policy asks for
// stops a run that is under way.
func (it *iteration) enabled(cr forge.ChangeRequest) *end {
	base, err := it.repo.MergeBase(it.ctx, "refs/heads/"+cr.TargetBranch, it.head)
	if err != nil {
		return it.fail(err)
	}
	_, facts, err := it.facts(cr, base)
	if err != nil {
		return it.fail(err)
	}
	on, err := classify.Enabled(it.policy, facts)
	if err != nil {
		return it.fail(fmt.Errorf("enabled_when: %w", err))
	}
	// A dry run with a local policy is someone trying a policy out, often on
	// a merge request that has no opt-in label yet.
	if on || (it.DryRun && it.LocalPolicy != nil) {
		if !on && it.work == nil { // said once, before the run begins
			it.Events.Infof("config", "enabled_when is false: a real run would skip this merge request; continuing because this is a dry run with --policy")
		}
		return nil
	}
	return it.skip("enabled_when is false for this merge request")
}

// facts computes what the classifier rules are evaluated on.
func (it *iteration) facts(cr forge.ChangeRequest, base string) (diff.Diff, classify.Facts, error) {
	df, err := diff.FromGit(it.ctx, it.repo.GitDir, base, cr.HeadSHA)
	if err != nil {
		return df, classify.Facts{}, err
	}
	meta := classify.Meta{Author: cr.Author, Labels: cr.Labels, TargetBranch: cr.TargetBranch, Draft: cr.Draft}
	return df, classify.ComputeFacts(df, meta, it.policy), nil
}
