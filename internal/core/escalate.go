package core

import (
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"

	"github.com/kjulin/firehose/internal/render"
	"github.com/kjulin/firehose/internal/secrets"
)

// askForPerson posts the comment that asks for a person, names the people the
// policy lists, and runs the operator's hook.
func (it *iteration) askForPerson(out Outcome, detail string) error {
	var mr mrRec
	if err := it.work.must(fileMR, &mr); err != nil {
		return err
	}
	var who []string
	for _, m := range it.policy.Escalation.Mention {
		switch m {
		case "author":
			who = append(who, mr.Author)
		case "reviewers":
			who = append(who, mr.Reviewers...)
		case "codeowners":
			it.Events.Verbosef("result", "escalation.mention: codeowners is not supported yet")
		default:
			who = append(who, strings.TrimPrefix(m, "@"))
		}
	}
	slices.Sort(who)
	who = slices.DeleteFunc(slices.Compact(who), func(u string) bool { return u == "" || u == it.self })
	// Observe mode never pings anyone.
	body := render.EscalationComment(render.Escalation{SHA: short(out.SHA), Headline: out.Reason, Detail: detail, Mention: who, Quiet: it.observe})
	// Agent-written text must not be able to open an HTML comment.
	body = strings.ReplaceAll(body, "<!--", "&lt;!--") + fmt.Sprintf("\n<!-- %s -->", escalationKey(out.SHA))
	if err := it.Forge.UpsertComment(it.ctx, it.ref, escalationKey(out.SHA), body); err != nil {
		return err
	}
	if hook := it.Operator.EscalationHook; hook != "" && !it.observe {
		cmd := exec.CommandContext(it.ctx, "sh", "-c", hook)
		cmd.Env = append(secrets.CleanEnv(os.Environ(), []string{it.Operator.Forge.TokenEnv}, nil),
			"FIREHOSE_MR_URL="+mr.URL, "FIREHOSE_REASON="+out.Reason,
			"FIREHOSE_PROJECT="+it.ref.Project, fmt.Sprintf("FIREHOSE_MR=%d", it.ref.IID), "FIREHOSE_SHA="+out.SHA)
		if b, err := cmd.CombinedOutput(); err != nil {
			it.Events.Infof("result", "escalation hook failed: %v: %s", err, oneLine(string(b)))
		}
	}
	return nil
}
