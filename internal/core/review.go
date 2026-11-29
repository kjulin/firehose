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
// the earlier ones of its own that no longer hold. Not reporting a finding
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
	// left in the checkout; the work directory is checked before each agent.
	if changed, err := it.run.Changed(it.ctx); err != nil {
		return it.fail(err)
	} else if len(changed) > 0 {
		ev.Infof("gate", "the reviewer left %d changed files in the checkout; they are discarded", len(changed))
		if err := it.run.Reset(it.ctx); err != nil {
			return it.fail(err)
		}
	}
	resolved, err := it.ownOpenThreads(answer.Resolved)
	if err != nil {
		return it.fail(err)
	}
	rev := reviewRec{Summary: answer.Summary, Findings: orEmpty(sortedFindings(answer.Findings)), Resolved: resolved}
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
// diff, the earlier threads that no longer hold as resolved, and then its
// summary as a comment. In a dry run the forge writes nothing.
func (it *iteration) post(rev reviewRec) error {
	for _, f := range rev.Findings {
		body := fmt.Sprintf("**%s: %s**\n\n%s", f.Severity, oneLine(f.Title), strings.TrimSpace(f.Body))
		if err := it.Forge.PostFinding(it.ctx, it.ref, it.head, f, body); err != nil {
			return fmt.Errorf("posting finding on %s:%d: %w", f.File, f.Line, err)
		}
	}
	for _, id := range rev.Resolved {
		if err := it.Forge.ResolveThread(it.ctx, it.ref, id); err != nil {
			return fmt.Errorf("resolving thread %s: %w", id, err)
		}
	}
	// The summary comes last, so that what it counts exists.
	summary := render.ReviewComment(render.Review{
		SHA: short(it.head), Summary: rev.Summary, Count: countBySeverity(rev.Findings), Resolved: len(rev.Resolved),
	})
	summary = strings.ReplaceAll(summary, "<!--", "&lt;!--") + "<!-- " + reviewKey(it.head) + " -->"
	return it.Forge.UpsertComment(it.ctx, it.ref, reviewKey(it.head), summary)
}

// ownOpenThreads returns those of ids that are unresolved review threads
// which firehose opened and in which nobody else has written, going by the
// comments in the work directory. The reviewer's word does not close what a
// person wrote.
func (it *iteration) ownOpenThreads(ids []string) ([]string, error) {
	var recs []commentRec
	if err := it.work.must(fileComments, &recs); err != nil {
		return nil, err
	}
	mine, seen := map[string]bool{}, map[string]bool{}
	for _, c := range recs {
		if seen[c.Thread] {
			continue
		}
		seen[c.Thread] = true // a thread belongs to whoever opened it
		mine[c.Thread] = c.ByFirehose && c.Resolvable && !c.Resolved
	}
	// A thread in which a person answered is no longer firehose's alone:
	// resolving it would fold their words away.
	for _, c := range recs {
		if !c.ByFirehose {
			mine[c.Thread] = false
		}
	}
	out := []string{}
	for _, id := range ids {
		if mine[id] {
			out = append(out, id)
			mine[id] = false // once
		} else {
			it.Events.Infof("review", "not resolving %q: not an open thread of firehose", id)
		}
	}
	return out, nil
}
