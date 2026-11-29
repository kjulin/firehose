package core

import (
	"fmt"
	"strings"

	"github.com/kjulin/firehose/internal/forge"
	"github.com/kjulin/firehose/internal/render"
	"github.com/kjulin/firehose/internal/roles"
	"github.com/kjulin/firehose/internal/runner"
)

// review has the reviewer agent review the commit, writes the review down
// and posts it.
//
// The open threads on the merge request are the list of open findings. A
// review only says what changes in that list: the findings that are new, and
// the threads that no longer hold, which it closes as any reviewer may. Not reporting a finding
// twice is the reviewer's job; it reads the threads in the comments.
func (it *iteration) review() *end {
	ev := it.Events
	it.status(forge.StatusPending, "reviewing")
	var answer roles.ReviewResult
	if esc, err := it.agent(runner.RoleReviewer, "review", roles.Schema(runner.RoleReviewer), &answer); err != nil {
		return it.fail(err)
	} else if esc != "" {
		return it.needsPerson(esc)
	}
	// The reviewer had a shell, and its sandbox lets a command write in the
	// run directory. The later agents must see the commit, not what a command
	// left in the checkout, ignored files included; the work directory is
	// checked before each agent.
	if err := it.run.Reset(it.ctx); err != nil {
		return it.fail(err)
	}
	rev := reviewRec{Summary: answer.Summary, Findings: orEmpty(sortedFindings(answer.Findings)), Resolved: orEmpty(answer.Resolved)}
	if err := it.work.put(fileReview, rev); err != nil {
		return it.fail(err)
	}
	for _, f := range rev.Findings {
		ev.Infof("review", "%s  %s:%d  %s\n%s", f.Severity, f.File, f.Line, oneLine(f.Title), strings.TrimSpace(f.Body))
	}
	ev.Infof("review", "%s, %d earlier resolved", countBySeverity(rev.Findings), len(rev.Resolved))
	if rev.Summary != "" {
		ev.Infof("review", "%s", strings.TrimSpace(rev.Summary))
	}
	if err := it.post(rev); err != nil {
		return it.fail(err)
	}
	return nil
}

// post puts a review on the merge request: each finding as a thread on the
// diff, the threads that no longer hold as resolved, and then its summary as
// a comment. In a dry run the forge writes nothing.
func (it *iteration) post(rev reviewRec) error {
	for _, f := range rev.Findings {
		body := fmt.Sprintf("**%s: %s**\n\n%s", f.Severity, oneLine(f.Title), strings.TrimSpace(f.Body))
		if err := it.Forge.PostFinding(it.ctx, it.ref, it.head, f, body); err != nil {
			return fmt.Errorf("posting finding on %s:%d: %w", f.File, f.Line, err)
		}
	}
	// The reviewer closes threads as any reviewer may. An id the forge does
	// not know is the reviewer's mistake, not a reason to stop the run.
	for _, id := range rev.Resolved {
		if err := it.Forge.ResolveThread(it.ctx, it.ref, id); err != nil {
			it.Events.Infof("review", "could not resolve thread %q: %v", id, err)
		}
	}
	// The summary comes last, so that what it counts exists.
	summary := render.ReviewComment(render.Review{
		SHA: short(it.head), Summary: rev.Summary, Count: countBySeverity(rev.Findings), Resolved: len(rev.Resolved),
	})
	summary = strings.ReplaceAll(summary, "<!--", "&lt;!--") + "<!-- " + reviewKey(it.head) + " -->"
	return it.Forge.UpsertComment(it.ctx, it.ref, reviewKey(it.head), summary)
}
