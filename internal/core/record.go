package core

import (
	"strings"

	"github.com/kjulin/firehose/internal/forge"
	"github.com/kjulin/firehose/internal/render"
)

// record writes the status comment of this commit: for people, what the run
// concluded, taken from the files of the work directory; for the next run,
// the hidden state.
func (it *iteration) record(out Outcome) error {
	if err := it.work.verify(); err != nil {
		return err
	}
	var mr mrRec
	var comments []commentRec
	var ci ciRec
	for name, dst := range map[string]any{fileMR: &mr, fileComments: &comments, fileCI: &ci} {
		if err := it.work.must(name, dst); err != nil {
			return err
		}
	}
	st := State{V: 1, SHA: it.head, Result: out.Result, Reason: out.Reason, Observe: it.observe,
		Input: input(mr.change(), forgeComments(comments), it.self)}
	// A run that ended while CI was still running did not depend on its result.
	if ci.State != string(forge.CIRunning) {
		st.CI = ci.State
	}

	// The stages that did not run left no file, and are not in the comment.
	var cl classifyRec
	var rev reviewRec
	var fix fixRec
	var apr approveRec
	has := map[string]bool{}
	for name, dst := range map[string]any{fileClassify: &cl, fileReview: &rev, fileFix: &fix, fileApprove: &apr} {
		ok, err := it.work.get(name, dst)
		if err != nil {
			return err
		}
		has[name] = ok
	}
	v := render.Status{
		SHA: short(it.head), Result: string(st.Result), Observe: st.Observe, Reason: st.Reason,
		Tier: cl.Tier, ApproverVerdict: apr.Verdict, ApproverReasons: apr.Reasons,
	}
	for _, r := range cl.Rules {
		v.Rules = append(v.Rules, render.Rule{ID: r.ID, Tier: r.Tier, Reason: r.Reason})
	}
	if cl.AgentPass != nil {
		v.AgentTier, v.AgentReason = cl.AgentPass.Tier, cl.AgentPass.Reasons
	}
	if has[fileReview] {
		v.Reviewed, v.ReviewCount = true, countBySeverity(rev.Findings)
	}
	if has[fileFix] {
		v.StewardMove, v.StewardPushed, v.StewardSummary = fix.Move, short(out.NewSHA), fix.Summary
	}
	// Agent-written text must not be able to open an HTML comment.
	body := strings.ReplaceAll(render.StatusComment(v), "<!--", "&lt;!--") + st.marker()
	return it.Forge.UpsertComment(it.ctx, it.ref, statusKey(it.head), body)
}
