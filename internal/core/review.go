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

// review has the reviewer agent review the commit. The findings become
// threads, and the review is written down.
func (it *iteration) review() *end {
	ev := it.Events
	var mr mrRec
	if err := it.work.must(fileMR, &mr); err != nil {
		return it.fail(err)
	}
	patch, _, err := it.work.raw(fileDiff)
	if err != nil {
		return it.fail(err)
	}
	fixes, err := it.stewardCommits(mr.BaseSHA)
	if err != nil {
		return it.fail(err)
	}
	if err := it.sinceLastReview(mr, fixes); err != nil {
		return it.fail(err)
	}

	it.status(forge.StatusPending, "reviewing")
	var answer roles.ReviewResult
	if esc, err := it.agent(runner.RoleReviewer, "review", roles.Schema(runner.RoleReviewer), &answer); err != nil {
		return it.fail(err)
	} else if esc != "" {
		return it.needsPerson(esc)
	}
	rev := reviewRec{
		Round: len(fixes) + 1, Summary: answer.Summary, Findings: orEmpty(answer.Findings),
		Truncated: workspace.Truncated(patch),
	}
	// The review is only written down once its threads exist: if posting
	// fails, a rerun on this commit must review and post again.
	if err := it.postFindings(rev.Findings); err != nil {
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

// sinceLastReview writes, for a review after a steward fix, what changed
// since the commit that the steward fixed: that commit was reviewed, and the
// review led to the fix. Without a steward fix there is no earlier review to
// build on, and the whole diff is reviewed as new.
//
// The file is left out when it would mislead: when the target branch was
// merged in since then, so that the diff would hold other people's changes,
// or when a diff was cut short, so that not everything was or can be seen.
func (it *iteration) sinceLastReview(mr mrRec, fixes []string) error {
	if len(fixes) == 0 {
		return nil
	}
	ctx, round := it.ctx, len(fixes)+1
	last, err := it.repo.Resolve(ctx, fixes[0]+"^")
	if err != nil {
		return err
	}
	if base, err := it.repo.MergeBase(ctx, "refs/heads/"+mr.TargetBranch, last); err != nil || base != mr.BaseSHA {
		it.Events.Infof("review", "round %d: the base moved since %s was reviewed; the whole diff is reviewed", round, short(last))
		return nil
	}
	// What the earlier review was given, and what this one would be given.
	reviewed, err := it.repo.Patch(ctx, mr.BaseSHA, last)
	if err != nil {
		return err
	}
	patch, err := it.repo.Patch(ctx, last, it.head)
	if err != nil {
		return err
	}
	if workspace.Truncated(reviewed) || workspace.Truncated(patch) {
		it.Events.Infof("review", "round %d: a diff is truncated; the whole diff is reviewed", round)
		return nil
	}
	it.Events.Infof("review", "round %d: last reviewed at %s", round, short(last))
	return it.work.put(fileSince, patch)
}

// postFindings posts the most severe findings as diff threads. A finding that
// already has a thread (after a crashed run) is not posted twice.
func (it *iteration) postFindings(findings []forge.Finding) error {
	fs := sortedFindings(findings)
	if it.DryRun {
		for _, f := range fs {
			it.Events.Infof("review", "%s  %s:%d  %s\n%s", f.Severity, f.File, f.Line, oneLine(f.Title), strings.TrimSpace(f.Body))
		}
		return nil
	}
	// A finding that already has its thread on this commit, from an earlier
	// run on it, is not posted again.
	comments, err := it.Forge.ListComments(it.ctx, it.ref)
	if err != nil {
		return err
	}
	posted := postedFindings(comments, it.self)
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
