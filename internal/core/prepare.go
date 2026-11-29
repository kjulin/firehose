package core

import (
	"strings"

	"github.com/kjulin/firehose/internal/forge"
)

// prepare sets up the run directory for an iteration that preflight let
// through: the checkout of the head commit, and the first files of the work
// directory, which are the merge request, its comments, the diff and the
// history. It decides nothing.
//
// From here on the iteration leaves a record on the merge request.
func (it *iteration) prepare() *end {
	ctx := it.ctx
	cr, base := it.seen.change, it.seen.base
	var err error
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
	hist, spend, err := it.history(base, comments)
	if err != nil {
		return it.fail(err)
	}
	for name, content := range map[string]any{
		fileMR: newMRRec(cr, base, it.self, switches(cr.Labels)), fileComments: newCommentRecs(comments, it.self),
		fileDiff: patch, fileHistory: hist, fileSpend: spend,
	} {
		if err = it.work.put(name, content); err != nil {
			return it.fail(err)
		}
	}
	return nil
}

// history collects what firehose recorded on this merge request in earlier
// runs: which commits it reviewed, which findings it posted, how many fixes
// the steward pushed and what the agents cost. No result is taken over: this
// run classifies and reviews afresh, also when an earlier run was on the same
// commit.
func (it *iteration) history(base string, comments []forge.Comment) (historyRec, spendRec, error) {
	used, err := it.repo.CountTrailer(it.ctx, base, it.head, stewardTrailer)
	if err != nil {
		return historyRec{}, spendRec{}, err
	}
	hist := historyRec{Reviewed: []reviewedRec{}, PostedFindings: postedFindings(comments, it.self), FixRoundsUsed: used}
	spend := spendRec{}
	for sha, s := range loadStates(comments, it.self) {
		if sha == it.head {
			// This run's record replaces that one, so its cost is carried
			// along here and stays in the budget.
			spend.USD = s.CostUSD
			continue
		}
		hist.EarlierCostUSD += s.CostUSD
		if s.Review != nil {
			hist.Reviewed = append(hist.Reviewed, reviewedRec{SHA: sha, Base: s.Base, Truncated: s.Truncated})
		}
	}
	return hist, spend, nil
}

// refresh reads the merge request and its comments again and rewrites their
// files. Agents and CI take time, and people act in the meantime. It ends the
// iteration when the head has moved, when the merge request is no longer
// open, or when someone switched firehose off.
func (it *iteration) refresh() (mrRec, []forge.Comment, *end) {
	var mr mrRec
	if err := it.work.must(fileMR, &mr); err != nil {
		return mr, nil, it.fail(err)
	}
	live, err := it.Forge.GetChange(it.ctx, it.ref)
	if err != nil {
		return mr, nil, it.fail(err)
	}
	if live.HeadSHA != it.head {
		return mr, nil, it.superseded(live.HeadSHA, nil)
	}
	comments, err := it.Forge.ListComments(it.ctx, it.ref)
	if err != nil {
		return mr, nil, it.fail(err)
	}
	over := switches(live.Labels)
	mr = newMRRec(live, mr.BaseSHA, it.self, over)
	recs := newCommentRecs(comments, it.self)
	if err := it.work.put(fileMR, mr); err != nil {
		return mr, nil, it.fail(err)
	}
	if err := it.work.put(fileComments, recs); err != nil {
		return mr, nil, it.fail(err)
	}
	switch {
	case over.Off:
		return mr, nil, it.skip("switched off for this merge request")
	case live.State != forge.StateOpen:
		return mr, nil, it.skip("merge request is " + string(live.State))
	}
	return mr, forgeComments(recs), nil
}

// postedFindings returns the keys of the finding threads firehose has posted.
func postedFindings(comments []forge.Comment, self string) []string {
	keys := []string{}
	for _, c := range comments {
		if c.Author != self {
			continue
		}
		if i := strings.Index(c.Body, findingPrefix); i >= 0 {
			key := c.Body[i:]
			if end := strings.IndexByte(key, ' '); end > 0 {
				keys = append(keys, key[:end])
			}
		}
	}
	return keys
}
