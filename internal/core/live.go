package core

import "github.com/kjulin/firehose/internal/forge"

// A run takes minutes, and people act in the meantime: they push, close the
// merge request, set a label or open a thread. Firehose reads the merge
// request again at two kinds of moments, and nowhere else: when the wait for
// CI is over, so that the agents judge what is there now, and immediately
// before it pushes, approves or merges, so that it does not act against what
// a person did meanwhile.

// live reads the merge request as it is now. It ends the iteration when the
// head has moved, when the merge request is no longer open, or when someone
// switched firehose off.
func (it *iteration) live() (forge.ChangeRequest, *end) {
	cr, err := it.Forge.GetChange(it.ctx, it.ref)
	switch {
	case err != nil:
		return cr, it.fail(err)
	case cr.HeadSHA != it.head:
		return cr, it.superseded(cr.HeadSHA, nil)
	case switches(cr.Labels).Off:
		return cr, it.skip("switched off for this merge request")
	case cr.State != forge.StateOpen:
		return cr, it.skip("merge request is " + string(cr.State))
	}
	return cr, nil
}

// liveRec is live, as the record that the stages work with.
func (it *iteration) liveRec() (mrRec, *end) {
	var was mrRec
	if err := it.work.must(fileMR, &was); err != nil {
		return was, it.fail(err)
	}
	cr, e := it.live()
	if e != nil {
		return was, e
	}
	return newMRRec(cr, was.BaseSHA, it.self, switches(cr.Labels)), nil
}
