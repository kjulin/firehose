package core

import (
	"fmt"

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
	if e := it.enabled(cr, base); e != nil {
		return e
	}

	it.seen = &seen{change: cr, base: base}
	return nil
}
