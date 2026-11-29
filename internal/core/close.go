package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/kjulin/firehose/internal/forge"
	"github.com/kjulin/firehose/internal/render"
	"github.com/kjulin/firehose/internal/secrets"
)

// close ends an iteration, however it ended. It is the only place that
// records a result: the state and the comment on the merge request, the
// comment that asks for a person, the status line on the commit, the run
// directory and the result line.
//
// An iteration that preflight turned away (not open, not enabled, switched off)
// leaves no record: there is no work directory.
func (it *iteration) close(e *end) (Outcome, error) {
	out := Outcome{SHA: it.head, Result: e.result, Reason: e.reason, NewSHA: e.newSHA}
	err := e.err
	// The forge refuses a finding, an approval or a merge for a commit that is
	// no longer the head; that is the same event as noticing it ourselves.
	if errors.Is(err, errSuperseded) || errors.Is(err, forge.ErrSHAMismatch) {
		it.Events.Verbosef("firehose", "stopped: %v", err)
		out.Result, out.Reason, err = Superseded, it.movedTo(e.movedTo), nil
	}

	if err == nil && it.work != nil {
		switch out.Result {
		case Superseded:
			// Keep what the run learned for this commit: the agent cost counts
			// towards the budget, and the comment must not stay "In progress".
			if serr := it.record(out); serr != nil {
				it.Events.Verbosef("firehose", "could not record the superseded state: %v", serr)
			}
		case Escalated:
			if err = it.record(out); err == nil {
				err = it.askForPerson(out, e.detail)
			}
		default:
			err = it.record(out)
		}
	}

	if err == nil && it.work != nil {
		it.collapseOlder()
	}
	it.finalStatus(out, err)
	if it.run != nil {
		keep := it.KeepRun || err != nil
		if keep {
			out.RunDir = it.run.Root
		}
		it.run.Close(keep)
	}
	if err != nil {
		return out, err
	}
	out.Observe = it.observe && out.Result != Skipped && out.Result != Escalated && out.Result != Superseded
	msg := string(out.Result)
	if out.Observe && it.DryRun {
		msg = "DRY RUN  would be " + msg
	} else if out.Observe {
		msg = "OBSERVE  would be " + msg
	} else if it.DryRun {
		msg = "DRY RUN  " + msg
	}
	if out.Reason != "" {
		msg += "  " + out.Reason
	}
	it.Events.Result(msg, map[string]any{"result": out.Result, "observe": out.Observe, "sha": out.SHA, "new_sha": out.NewSHA})
	return out, nil
}

// checkpoint stores the work directory on the merge request in the middle of
// an iteration, so that a run that dies later does not lose what was paid for.
func (it *iteration) checkpoint() *end {
	st, err := it.state()
	if err == nil {
		err = it.save(st)
	}
	if err != nil {
		return it.fail(err)
	}
	return nil
}

// record stores the work directory on the merge request with the result.
func (it *iteration) record(out Outcome) error {
	st, err := it.state()
	if err != nil {
		return err
	}
	st.Result, st.Reason = out.Result, out.Reason
	st.Observe = it.observe && out.Result != Superseded
	st.Superseded = out.Result == Superseded

	// What this run saw, so that a watcher starts another only when it changed.
	var mr mrRec
	var recs []commentRec
	var ci ciRec
	if err := it.work.must(fileMR, &mr); err != nil {
		return err
	}
	if err := it.work.must(fileComments, &recs); err != nil {
		return err
	}
	if _, err := it.work.get(fileCI, &ci); err != nil {
		return err
	}
	st.Input, st.CI = input(mr.change(), forgeComments(recs), it.self), ci.State
	return it.save(st)
}

func (it *iteration) save(st *State) error {
	return it.Forge.UpsertComment(it.ctx, it.ref, statusKey(st.SHA), st.render())
}

// state assembles, from the files of the work directory, what firehose keeps
// on the merge request for this commit.
func (it *iteration) state() (*State, error) {
	if err := it.work.verify(); err != nil {
		return nil, err
	}
	st := &State{V: 1, SHA: it.head}
	var cl classifyRec
	var rev reviewRec
	var stw stewardRec
	var apr approverRec
	var spend spendRec
	if ok, err := it.work.get(fileClassify, &cl); err != nil {
		return nil, err
	} else if ok {
		st.Tier, st.Rules, st.AgentPass, st.Policy = cl.Tier, cl.Rules, cl.AgentPass, cl.Policy
	}
	if ok, err := it.work.get(fileReview, &rev); err != nil {
		return nil, err
	} else if ok {
		st.Review = &Review{Summary: rev.Summary, Findings: rev.Findings}
		st.Base, st.Truncated = rev.Base, rev.Truncated
	}
	if ok, err := it.work.get(fileSteward, &stw); err != nil {
		return nil, err
	} else if ok {
		st.Steward = &StewardRec{Move: stw.Move, Summary: stw.Summary, Pushed: stw.Pushed}
	}
	if ok, err := it.work.get(fileApprover, &apr); err != nil {
		return nil, err
	} else if ok {
		st.Approver = &ApproverRec{Verdict: apr.Verdict, Reasons: apr.Reasons, Fixable: apr.Fixable}
	}
	if _, err := it.work.get(fileSpend, &spend); err != nil {
		return nil, err
	}
	st.CostUSD = spend.USD
	return st, nil
}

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

// finalStatus replaces the "pending: <stage>" line with the outcome, so that
// no run leaves a stage behind that is no longer happening. It does nothing
// for a run that never wrote a status, such as one that was skipped at once.
//
// A person is always needed after an escalation and in observe mode; both are
// shown as pending, not as a failure: a red line reads as broken CI and would
// stay red after the person has acted.
func (it *iteration) finalStatus(out Outcome, runErr error) {
	if !it.statusSet {
		return
	}
	state, text := forge.StatusSuccess, ""
	observed := it.observe && (out.Result == Pushed || out.Result == Approved || out.Result == Merged)
	switch {
	case runErr != nil:
		state, text = forge.StatusError, "the run failed; see firehose's logs"
	case observed:
		state, text = forge.StatusPending, "observe only, would be "+string(out.Result)+"; waiting for a person"
	case out.Result == Escalated:
		state, text = forge.StatusPending, "waiting for a person: "+out.Reason
	case out.Result == Pushed:
		text = "fix pushed, continues on " + short(out.NewSHA)
	case out.Result == Approved:
		text = "approved"
		if out.Reason != "" {
			text += "; " + out.Reason
		}
	case out.Result == Merged:
		text = "approved and merged"
	case out.Result == Superseded:
		text = out.Reason
	case out.Result == Skipped:
		text = "skipped: " + out.Reason
	default:
		return
	}
	// The run's own context may be cancelled, and that is exactly when the
	// line must not stay at a stage.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(it.ctx), 15*time.Second)
	defer cancel()
	it.writeStatus(ctx, state, text)
}

// movedTo is the reason line of a superseded iteration. now is where the head
// went, when the stage that noticed knew.
func (it *iteration) movedTo(now string) string {
	if now == "" {
		if live, err := it.Forge.GetChange(it.ctx, it.ref); err == nil && live.HeadSHA != it.head {
			now = live.HeadSHA
		}
	}
	if now == "" {
		return fmt.Sprintf("the head is no longer %s; run again", short(it.head))
	}
	return fmt.Sprintf("the head moved from %s to %s; run again", short(it.head), short(now))
}

// collapseOlder folds away the status comments of earlier commits, now that
// this commit has its own.
func (it *iteration) collapseOlder() {
	if it.DryRun {
		return
	}
	comments, err := it.Forge.ListComments(it.ctx, it.ref)
	if err != nil {
		it.Events.Verbosef("firehose", "could not read the older status comments: %v", err)
		return
	}
	for sha, s := range loadStates(comments, it.self) {
		if sha == it.head || s.Superseded {
			continue
		}
		s.Superseded = true
		if err := it.Forge.UpsertComment(it.ctx, it.ref, statusKey(sha), s.render()); err != nil {
			it.Events.Verbosef("firehose", "could not mark %s superseded: %v", short(sha), err)
		}
	}
}
