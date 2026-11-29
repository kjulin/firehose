package core

// prepare sets up the run directory for an iteration that preflight let
// through: the checkout of the head commit, and the first files of the work
// directory, which are the merge request, its comments and the diff. It
// decides nothing, and it takes nothing over from earlier runs.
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
	for name, content := range map[string]any{
		fileMR:       newMRRec(cr, base, it.self, switches(cr.Labels)),
		fileComments: newCommentRecs(comments, it.self),
		fileDiff:     patch,
	} {
		if err = it.work.put(name, content); err != nil {
			return it.fail(err)
		}
	}
	return nil
}
