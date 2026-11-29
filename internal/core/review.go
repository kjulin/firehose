package core

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	"github.com/kjulin/firehose/internal/forge"
	"github.com/kjulin/firehose/internal/roles"
	"github.com/kjulin/firehose/internal/runner"
	"github.com/kjulin/firehose/internal/workspace"
)

// review has the reviewer agent review the commit, once: a later run on the
// same commit finds the review in the work directory, restored from the merge
// request. The findings become threads, and the review is written down.
func (it *iteration) review() *end {
	ev := it.Events
	var rev reviewRec
	if ok, err := it.work.get(fileReview, &rev); err != nil {
		return it.fail(err)
	} else if ok {
		ev.Infof("review", "already reviewed: %s", countBySeverity(rev.Findings))
		return nil
	}
	var mr mrRec
	var hist historyRec
	if err := it.work.must(fileMR, &mr); err != nil {
		return it.fail(err)
	}
	if err := it.work.must(fileHistory, &hist); err != nil {
		return it.fail(err)
	}
	patch, _, err := it.work.raw(fileDiff)
	if err != nil {
		return it.fail(err)
	}
	if err := it.sinceLastReview(mr, hist); err != nil {
		return it.fail(err)
	}

	it.status(forge.StatusPending, "reviewing")
	var answer roles.ReviewResult
	if esc, err := it.agent(runner.RoleReviewer, "review", roles.Schema(runner.RoleReviewer), &answer); err != nil {
		return it.fail(err)
	} else if esc != "" {
		return it.needsPerson(esc)
	}
	rev = reviewRec{
		Round: len(hist.Reviewed) + 1, Summary: answer.Summary, Findings: orEmpty(answer.Findings),
		Base: mr.BaseSHA, Truncated: workspace.Truncated(patch),
	}
	// The review is only written down once its threads exist: if posting
	// fails, a rerun on this commit must review and post again.
	if err := it.postFindings(rev.Findings, hist.PostedFindings); err != nil {
		return it.fail(err)
	}
	if it.DryRun {
		ev.Infof("review", "%s", countBySeverity(rev.Findings))
	} else {
		ev.Infof("review", "%s posted", countBySeverity(rev.Findings))
	}
	if rev.Summary != "" {
		ev.Infof("review", "%s", strings.TrimSpace(rev.Summary))
	}
	if err := it.work.put(fileReview, rev); err != nil {
		return it.fail(err)
	}
	return it.checkpoint()
}

// sinceLastReview writes the diff since the closest reviewed ancestor of the
// head, for a later review round. After a force-push no reviewed commit may
// be an ancestor; the file is then left out. A commit that was reviewed
// against another base (the target branch was merged in, or the merge request
// was retargeted) is no starting point either: the diff from it to head is
// not the unreviewed part of the merge request. Nor is a commit whose review
// saw a truncated diff. When the diff since the last review is itself
// truncated, the file is left out: the reviewer must not take the lines that
// were cut off for lines it has reviewed.
func (it *iteration) sinceLastReview(mr mrRec, hist historyRec) error {
	round := len(hist.Reviewed) + 1
	last, dist := "", 0
	for _, r := range hist.Reviewed {
		if r.Base != mr.BaseSHA || r.Truncated {
			continue
		}
		if n, ok := it.repo.CommitsSince(it.ctx, r.SHA, it.head); ok && (last == "" || n < dist) {
			last, dist = r.SHA, n
		}
	}
	if last == "" {
		return nil
	}
	patch, err := it.repo.Patch(it.ctx, last, it.head)
	if err != nil {
		return err
	}
	if workspace.Truncated(patch) {
		it.Events.Infof("review", "round %d: the diff since %s is truncated and is left out", round, short(last))
		return nil
	}
	it.Events.Infof("review", "round %d: last reviewed at %s, %d commit(s) since", round, short(last), dist)
	return it.work.put(fileSince, patch)
}

// postFindings posts the most severe findings as diff threads. A finding that
// already has a thread (after a crashed run) is not posted twice.
func (it *iteration) postFindings(findings []forge.Finding, posted []string) error {
	fs := sortedFindings(findings)
	if it.DryRun {
		for _, f := range fs {
			it.Events.Infof("review", "%s  %s:%d  %s\n%s", f.Severity, f.File, f.Line, oneLine(f.Title), strings.TrimSpace(f.Body))
		}
		return nil
	}
	if len(fs) > maxDiscussionFindings {
		fs = fs[:maxDiscussionFindings]
	}
	for _, f := range fs {
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%s", f.File, f.Line, f.Title)))
		key := findingPrefix + short(it.head) + ":" + hex.EncodeToString(sum[:6])
		if slices.Contains(posted, key) {
			continue
		}
		body := fmt.Sprintf("**%s: %s**\n\n%s\n\n<!-- %s -->", f.Severity, oneLine(f.Title), strings.TrimSpace(f.Body), key)
		if err := it.Forge.PostFinding(it.ctx, it.ref, it.head, f, body); err != nil {
			return fmt.Errorf("posting finding on %s:%d: %w", f.File, f.Line, err)
		}
	}
	return nil
}
