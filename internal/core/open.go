package core

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/kjulin/firehose/internal/classify"
	"github.com/kjulin/firehose/internal/config"
	"github.com/kjulin/firehose/internal/diff"
	"github.com/kjulin/firehose/internal/forge"
)

// open reads the merge request, the policy and what firehose recorded
// earlier, and decides whether the iteration takes place at all. If it does,
// it creates the run directory and writes the first files of the work
// directory: the merge request, its comments, the diff and the history.
func (it *iteration) open() *end {
	ctx, ev := it.ctx, it.Events
	cr, err := it.Forge.GetChange(ctx, it.ref)
	if err != nil {
		return it.fail(err)
	}
	head := cr.HeadSHA
	it.head = head
	ev.Infof("firehose", "%s!%d @ %s  %q", it.ref.Project, it.ref.IID, short(head), cr.Title)
	if cr.State != forge.StateOpen {
		return it.skip("merge request is " + string(cr.State))
	}
	if cr.SourceProject != "" && cr.SourceProject != it.ref.Project {
		return it.skip("merge requests from forks are not supported")
	}
	if it.self, err = it.Forge.Self(ctx); err != nil {
		return it.fail(err)
	}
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
	if tip, err := it.repo.Resolve(ctx, "refs/heads/"+cr.SourceBranch); err == nil && tip != head {
		return it.superseded(tip, fmt.Errorf("the forge reports %s, the branch %s is at %s", short(head), cr.SourceBranch, short(tip)))
	}
	if !it.repo.Has(ctx, head) {
		return it.fail(fmt.Errorf("head %s is not in the repository after fetch", short(head)))
	}

	// Policy comes from the target branch, never from the MR.
	target := "refs/heads/" + cr.TargetBranch
	raw, source := it.LocalPolicy, it.LocalPolicyPath+" (local file, used instead of the target branch)"
	if raw == nil {
		source = fmt.Sprintf("%s from %s", config.PolicyFile, cr.TargetBranch)
		raw, err = it.repo.ReadFile(ctx, target, config.PolicyFile)
		if errors.Is(err, fs.ErrNotExist) {
			return it.skip(fmt.Sprintf("no %s on %s (use --policy to run with a local policy file)", config.PolicyFile, cr.TargetBranch))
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

	base, err := it.repo.MergeBase(ctx, target, head)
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

	comments, err := it.Forge.ListComments(ctx, it.ref)
	if err != nil {
		return it.fail(err)
	}
	over, err := parseOverrides(ctx, it.Forge, cr, comments, it.self)
	if err != nil {
		return it.fail(err)
	}
	if over.Off {
		return it.skip("switched off for this merge request")
	}
	states := loadStates(comments, it.self)
	earlier := states[head] // what an earlier run recorded for this very commit
	if earlier != nil && (earlier.Result == Approved || earlier.Result == Merged) && !earlier.Observe {
		return &end{result: earlier.Result, reason: "already done for this commit"}
	}

	// From here on the iteration takes place, and leaves a record.
	if it.run, err = it.repo.NewRun(ctx, head); err != nil {
		return it.fail(err)
	}
	it.work = newWorkdir(it.run)
	it.work.stray = func(name string) {
		it.Events.Infof("gate", "removed work/%s, which firehose did not write", name)
	}
	if err = os.MkdirAll(filepath.Join(it.run.Root, "logs"), 0o700); err != nil {
		return it.fail(err)
	}
	patch, err := it.repo.Patch(ctx, base, head)
	if err != nil {
		return it.fail(err)
	}
	used, err := it.repo.CountTrailer(ctx, base, head, stewardTrailer)
	if err != nil {
		return it.fail(err)
	}
	hist := historyRec{Reviewed: []reviewedRec{}, PostedFindings: postedFindings(comments, it.self), FixRoundsUsed: used}
	spend := spendRec{}
	for sha, s := range states {
		if sha == head {
			continue
		}
		hist.EarlierCostUSD += s.CostUSD
		if s.Review != nil {
			hist.Reviewed = append(hist.Reviewed, reviewedRec{SHA: sha, Base: s.Base, Truncated: s.Truncated})
		}
	}
	if earlier != nil {
		// A rerun on the same commit keeps the review and the classifier
		// agent's answer, and redoes the steward and the approver.
		hist.AgentPass, spend.USD = earlier.AgentPass, earlier.CostUSD
	}
	for name, content := range map[string]any{
		fileMR: newMRRec(cr, base, it.self, over), fileComments: newCommentRecs(comments, it.self),
		fileDiff: patch, fileHistory: hist, fileSpend: spend,
	} {
		if err = it.work.put(name, content); err != nil {
			return it.fail(err)
		}
	}
	if earlier != nil && earlier.Review != nil {
		rev := reviewRec{Round: len(hist.Reviewed) + 1, Summary: earlier.Review.Summary, Findings: earlier.Review.Findings, Base: earlier.Base, Truncated: earlier.Truncated}
		if err = it.work.put(fileReview, rev); err != nil {
			return it.fail(err)
		}
	}
	it.supersedeOlder(states)
	it.status(forge.StatusPending, "classifying")
	return nil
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
	// A command whose author cannot be verified stops the run: it may be an
	// "off" from someone who is allowed to set it.
	over, err := parseOverrides(it.ctx, it.Forge, live, comments, it.self)
	if err != nil {
		return mr, nil, it.fail(err)
	}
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

// facts computes what the classifier rules are evaluated on.
func (it *iteration) facts(cr forge.ChangeRequest, base string) (diff.Diff, classify.Facts, error) {
	df, err := diff.FromGit(it.ctx, it.repo.GitDir, base, cr.HeadSHA)
	if err != nil {
		return df, classify.Facts{}, err
	}
	meta := classify.Meta{Author: cr.Author, Labels: cr.Labels, TargetBranch: cr.TargetBranch, Draft: cr.Draft}
	return df, classify.ComputeFacts(df, meta, it.policy), nil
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

// supersedeOlder collapses the status comments of earlier SHAs.
func (it *iteration) supersedeOlder(states map[string]*State) {
	for sha, s := range states {
		if sha == it.head || s.Superseded {
			continue
		}
		s.Superseded = true
		if err := it.Forge.UpsertComment(it.ctx, it.ref, statusKey(sha), s.render()); err != nil {
			it.Events.Verbosef("firehose", "could not mark %s superseded: %v", short(sha), err)
		}
	}
}
