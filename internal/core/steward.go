package core

import (
	"errors"
	"fmt"
	"strings"

	"github.com/kjulin/firehose/internal/forge"
	"github.com/kjulin/firehose/internal/roles"
	"github.com/kjulin/firehose/internal/runner"
	"github.com/kjulin/firehose/internal/workspace"
)

// The moves of the steward that keep the pipeline going. Its third move, to
// escalate, ends the iteration inside the stage.
const (
	moveFix     = "fix"
	movePropose = "propose"
)

// steward has the steward agent look at everything between this commit and a
// merge and pick one move. It writes the move and the steward's account of
// it, and returns the move: a fix to be pushed, or a proposal for approval.
func (it *iteration) steward() (move string, e *end) {
	ctx, ev := it.ctx, it.Events
	var pol policyRec
	if err := it.work.must(filePolicy, &pol); err != nil {
		return "", it.fail(err)
	}
	// A rejection is in the work directory when this is the second time
	// round: the steward reads it there.
	rejected := it.work.has(fileApprover)

	ev.Infof("steward", "started (%d of %d fix rounds used)", pol.FixRoundsUsed, pol.FixRoundsMax)
	it.status(forge.StatusPending, "steward is working")
	var answer roles.StewardResult
	if esc, err := it.agent(runner.RoleSteward, "steward", roles.Schema(runner.RoleSteward), &answer); err != nil {
		return "", it.fail(err)
	} else if esc != "" {
		return "", it.needsPerson(esc)
	}
	changed, err := it.run.Changed(ctx)
	if err != nil {
		return "", it.fail(err)
	}
	rec := stewardRec{Move: answer.Move, Summary: answer.Summary, CommitMessage: answer.CommitMessage, Changed: orEmpty(changed)}
	if err := it.work.put(fileSteward, rec); err != nil {
		return "", it.fail(err)
	}
	ev.Infof("steward", "move: %s%s", rec.Move, filesNote(changed))
	if rec.Summary != "" {
		ev.Infof("steward", "%s", strings.TrimSpace(rec.Summary))
	}
	if it.DryRun && len(changed) > 0 {
		ev.Infof("steward", "changed: %s", strings.Join(changed, ", "))
	}

	switch rec.Move {
	case moveFix:
		return moveFix, nil
	case "escalate":
		return "", it.needsPerson("steward: " + orDefault(strings.TrimSpace(rec.Summary), "no reason given"))
	case movePropose:
	default:
		return "", it.needsPerson(fmt.Sprintf("steward returned an unknown move %q", rec.Move))
	}
	if rejected {
		return "", it.needsPerson("steward proposed approval again after a rejection without changing anything")
	}
	// The approver must judge the commit, not whatever the steward left in
	// the checkout (edits, build output).
	if len(changed) > 0 {
		ev.Infof("gate", "steward proposed approval but left %d changed files; they are discarded", len(changed))
	}
	if err := it.run.Reset(ctx); err != nil {
		return "", it.fail(err)
	}
	// The record must not list edits that were just discarded.
	if len(changed) > 0 {
		rec.Changed = []string{}
		if err := it.work.put(fileSteward, rec); err != nil {
			return "", it.fail(err)
		}
	}
	return movePropose, nil
}

// push validates the steward's fix and, outside observe mode, commits and
// pushes it. The agent never commits: firehose commits exactly the paths it
// checked. That ends the iteration; the next one is for the new commit.
func (it *iteration) push() *end {
	ctx, ev := it.ctx, it.Events
	var mr mrRec
	var pol policyRec
	var rec stewardRec
	for name, v := range map[string]any{fileMR: &mr, filePolicy: &pol, fileSteward: &rec} {
		if err := it.work.must(name, v); err != nil {
			return it.fail(err)
		}
	}
	changed, used := rec.Changed, pol.FixRoundsUsed
	if len(changed) == 0 {
		return it.needsPerson("steward chose to fix but changed no files")
	}
	var blocked []string
	if mr.SwitchedOff.NoSteward {
		blocked = append(blocked, "steward fixes are switched off for this merge request")
	}
	if max := it.policy.MaxEditRounds(); used >= max {
		blocked = append(blocked, fmt.Sprintf("fix rounds exhausted (%d of %d used)", used, max))
	}
	deny := append(append([]string{}, it.policy.Agents.Steward.Paths.Deny...), it.policy.ProtectedGlobs()...)
	if bad := workspace.CheckPaths(changed, it.policy.Agents.Steward.Paths.Allow, deny); len(bad) > 0 {
		blocked = append(blocked, "edits outside the allowed paths: "+strings.Join(bad, ", "))
	}
	if mr.HasConflicts {
		blocked = append(blocked, "merge request has conflicts")
	}
	if err := it.Scrubber.CheckFiles(it.run.Worktree, changed); err != nil {
		blocked = append(blocked, err.Error())
	}
	msg := strings.TrimSpace(rec.CommitMessage)
	if msg == "" {
		msg = "Apply firehose steward fixes"
	}
	msg += fmt.Sprintf("\n\n%s: round %d\n", stewardTrailer, used+1)
	if err := it.Scrubber.Check("commit message", []byte(msg)); err != nil {
		blocked = append(blocked, err.Error())
	}
	if len(blocked) > 0 {
		ev.Infof("gate", "fix refused: %s", strings.Join(blocked, "; "))
		return it.needsPerson("steward fix refused: " + strings.Join(blocked, "; "))
	}
	ev.Infof("gate", "paths allowed, fix round %d of %d", used+1, it.policy.MaxEditRounds())

	if it.observe {
		return &end{result: Pushed, reason: fmt.Sprintf("%d files", len(changed))}
	}
	newSHA, err := it.run.Commit(ctx, changed, msg, it.CommitName, it.CommitEmail)
	if err != nil {
		return it.fail(err)
	}
	// The push is a compare-and-swap on the branch: it fails if the head moved.
	if err = it.run.Push(ctx, it.remote, mr.SourceBranch, it.head); err != nil {
		if errors.Is(err, workspace.ErrRemoteMoved) {
			return it.superseded("", err)
		}
		return it.fail(err)
	}
	ev.Infof("push", "%s pushed to %s", short(newSHA), mr.SourceBranch)
	rec.Pushed = newSHA
	if err := it.work.put(fileSteward, rec); err != nil {
		return it.fail(err)
	}
	return &end{result: Pushed, newSHA: newSHA, reason: "run again for " + short(newSHA)}
}
