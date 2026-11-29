package core

import "github.com/kjulin/firehose/internal/config"

// prepare sets up the run directory for an iteration that preflight let
// through: the checkout of the head commit, and the first files of the work
// directory, which are the merge request, its comments, the diff and what the
// policy allows. It decides nothing, and it takes nothing over from earlier
// runs.
//
// From here on the iteration leaves a record on the merge request.
func (it *iteration) prepare() *end {
	ctx := it.ctx
	cr, e := it.live()
	if e != nil {
		return e
	}
	base, err := it.repo.MergeBase(ctx, "refs/heads/"+cr.TargetBranch, it.head)
	if err != nil {
		return it.fail(err)
	}
	if it.self, err = it.Forge.Self(ctx); err != nil {
		return it.fail(err)
	}
	comments, err := it.Forge.ListComments(ctx, it.ref)
	if err != nil {
		return it.fail(err)
	}
	if it.run, err = it.repo.NewRun(ctx, it.head); err != nil {
		return it.fail(err)
	}
	it.work = newWorkdir(it.run)
	it.work.stray = func(name string) {
		it.Events.Infof("gate", "removed work/%s, which firehose did not write", name)
	}
	patch, err := it.repo.Patch(ctx, base, it.head)
	if err != nil {
		return it.fail(err)
	}
	fixes, err := it.stewardCommits(base)
	if err != nil {
		return it.fail(err)
	}
	for name, content := range map[string]any{
		fileMR:       newMRRec(cr, base, it.self, switches(cr.Labels)),
		fileComments: newCommentRecs(comments, it.self),
		fileDiff:     patch,
		filePolicy:   it.allowed(len(fixes)),
	} {
		if err = it.work.put(name, content); err != nil {
			return it.fail(err)
		}
	}
	return nil
}

// allowed is what the policy and the operator allow on this merge request.
func (it *iteration) allowed(fixRoundsUsed int) policyRec {
	approve, merge := config.EffectiveCeilings(it.policy, it.Operator)
	paths := it.policy.Agents.Steward.Paths
	return policyRec{
		Tiers: it.policy.Tiers, ApproveCeiling: approve, MergeCeiling: merge,
		FixRoundsUsed: fixRoundsUsed, FixRoundsMax: it.policy.MaxEditRounds(),
		StewardMayEdit:     orEmpty(paths.Allow),
		StewardMayNotEdit:  append(append([]string{}, paths.Deny...), it.policy.ProtectedGlobs()...),
		ApprovalNeedsGreen: it.policy.RequireCIGreen(),
	}
}
