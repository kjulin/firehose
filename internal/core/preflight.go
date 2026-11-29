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

// seen is what preflight read, kept for prepare so that it is not read twice.
type seen struct {
	change forge.ChangeRequest
	base   string // merge base of the target branch and the head
}

// preflight decides whether firehose runs on this merge request at all. It
// runs when the merge request is open, no person has switched firehose off
// with the firehose:off label, and the policy on the target branch enables
// it. Nothing firehose did earlier is asked: a run on a commit it has already
// handled is a full, fresh run.
//
// It needs one call to the forge and the repository. It writes nothing, here
// or on the merge request.
func (it *iteration) preflight() *end {
	ctx, ev := it.ctx, it.Events
	cr, err := it.Forge.GetChange(ctx, it.ref)
	if err != nil {
		return it.fail(err)
	}
	it.head = cr.HeadSHA
	ev.Infof("firehose", "%s!%d @ %s  %q", it.ref.Project, it.ref.IID, short(it.head), cr.Title)
	if cr.State != forge.StateOpen {
		return it.skip("merge request is " + string(cr.State))
	}
	if cr.SourceProject != "" && cr.SourceProject != it.ref.Project {
		return it.skip("merge requests from forks are not supported")
	}
	if switches(cr.Labels).Off {
		return it.skip("switched off for this merge request")
	}

	// The policy is in the repository, on the target branch.
	if it.remote, err = it.Forge.GitRemote(ctx, it.ref.Project); err != nil {
		return it.fail(err)
	}
	if it.repo, err = it.Workspace.Open(ctx, it.ref.Project, it.remote); err != nil {
		return it.fail(err)
	}
	// Right after a push the forge's API can still report the previous head.
	// The branch was fetched a moment ago; if it is elsewhere, this head is
	// already stale and no agent should run on it. This comes before the
	// check below: after a force-push the stale head may not have been
	// fetched at all.
	if tip, err := it.repo.Resolve(ctx, "refs/heads/"+cr.SourceBranch); err == nil && tip != it.head {
		return it.superseded(tip, fmt.Errorf("the forge reports %s, the branch %s is at %s", short(it.head), cr.SourceBranch, short(tip)))
	}
	if !it.repo.Has(ctx, it.head) {
		return it.fail(fmt.Errorf("head %s is not in the repository after fetch", short(it.head)))
	}
	if e := it.loadPolicy(cr.TargetBranch); e != nil {
		return e
	}
	base, err := it.repo.MergeBase(ctx, "refs/heads/"+cr.TargetBranch, it.head)
	if err != nil {
		return it.fail(err)
	}
	_, facts, err := it.facts(cr, base)
	if err != nil {
		return it.fail(err)
	}
	if on, err := classify.Enabled(it.policy, facts); err != nil {
		return it.fail(fmt.Errorf("enabled_when: %w", err))
	} else if !on {
		// A dry run with a local policy is someone trying a policy out, often
		// on a merge request that has no opt-in label yet.
		if !it.DryRun || it.LocalPolicy == nil {
			return it.skip("enabled_when is false for this merge request")
		}
		ev.Infof("config", "enabled_when is false: a real run would skip this merge request; continuing because this is a dry run with --policy")
	}

	it.seen = &seen{change: cr, base: base}
	return nil
}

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

// facts computes what the classifier rules are evaluated on.
func (it *iteration) facts(cr forge.ChangeRequest, base string) (diff.Diff, classify.Facts, error) {
	df, err := diff.FromGit(it.ctx, it.repo.GitDir, base, cr.HeadSHA)
	if err != nil {
		return df, classify.Facts{}, err
	}
	meta := classify.Meta{Author: cr.Author, Labels: cr.Labels, TargetBranch: cr.TargetBranch, Draft: cr.Draft}
	return df, classify.ComputeFacts(df, meta, it.policy), nil
}
