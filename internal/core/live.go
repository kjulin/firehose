package core

import "github.com/kjulin/firehose/internal/forge"

// A run takes minutes, and people act in the meantime: they push, close the
// merge request, set a label or open a thread, and CI finishes. So firehose
// reads the merge request more than once: when it prepares the run, while it
// waits for CI, and immediately before it pushes, approves or merges. All of
// these are the same read.

// live reads the merge request as it is now: the merge request itself, its
// comments and the state of CI. It ends the iteration when the head has
// moved, when the merge request is no longer open, or when the policy no
// longer enables it, for example because a label was taken away. Otherwise
// it writes what it read to the work directory, and nothing else writes
// those three files.
func (it *iteration) live() (mrRec, ciRec, *end) {
	ctx := it.ctx
	var mr mrRec
	var ci ciRec
	cr, err := it.Forge.GetChange(ctx, it.ref)
	switch {
	case err != nil:
		return mr, ci, it.fail(err)
	case cr.HeadSHA != it.head:
		return mr, ci, it.superseded(cr.HeadSHA, nil)
	case cr.State != forge.StateOpen:
		return mr, ci, it.skip("merge request is " + string(cr.State))
	}
	if e := it.enabled(cr); e != nil {
		return mr, ci, e
	}
	base, err := it.repo.MergeBase(ctx, "refs/heads/"+cr.TargetBranch, it.head)
	if err != nil {
		return mr, ci, it.fail(err)
	}
	comments, err := it.Forge.ListComments(ctx, it.ref)
	if err != nil {
		return mr, ci, it.fail(err)
	}
	status, err := it.Forge.CIStatus(ctx, it.ref, it.head)
	if err != nil {
		return mr, ci, it.fail(err)
	}
	mr, ci = newMRRec(cr, base, it.self, switches(cr.Labels)), newCIRec(status)
	for name, content := range map[string]any{
		fileMR: mr, fileComments: newCommentRecs(comments, it.self), fileCI: ci,
	} {
		if err := it.work.put(name, content); err != nil {
			return mr, ci, it.fail(err)
		}
	}
	return mr, ci, nil
}
