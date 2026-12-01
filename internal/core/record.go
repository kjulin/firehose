package core

import (
	"fmt"
	"strings"

	"github.com/kjulin/firehose/internal/render"
)

// record writes the status comment of this commit: what the run concluded,
// taken from the files of the work directory.
func (it *iteration) record(out Outcome) error {
	if err := it.work.verify(); err != nil {
		return err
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
		SHA: short(it.head), Result: string(out.Result), Observe: it.observe, Reason: out.Reason,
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
	body := strings.ReplaceAll(render.StatusComment(v), "<!--", "&lt;!--") + fmt.Sprintf("<!-- %s -->", statusKey(it.head))
	return it.Forge.UpsertComment(it.ctx, it.ref, statusKey(it.head), body)
}
