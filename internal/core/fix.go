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

const moveEscalate = "escalate"

// fix runs when the commit is not approved: CI failed, a person left a
// thread open, or the approver rejected it. For an approved commit it does
// nothing. Otherwise it ends the iteration: the steward agent fixes what
// stands in the way and firehose pushes the fix, or the merge request goes
// to a person. The steward is not asked when firehose could not push a fix
// anyway.
func (it *iteration) fix() *end {
	ctx, ev := it.ctx, it.Events
	var mr mrRec
	var pol policyRec
	var apr approveRec
	for name, v := range map[string]any{fileMR: &mr, filePolicy: &pol, fileApprove: &apr} {
		if err := it.work.must(name, v); err != nil {
			return it.fail(err)
		}
	}
	if apr.Approved {
		return nil
	}
	if cannot := it.cannotPush(mr, pol.FixRoundsUsed); len(cannot) > 0 {
		why := "not ready to merge: "
		if apr.Verdict == verdictReject {
			why = "approver rejected: "
		}
		ev.Infof("gate", "steward not asked: %s", strings.Join(cannot, "; "))
		return it.needsPerson(why + strings.Join(apr.Reasons, "; ") + "; no fix by the steward: " + strings.Join(cannot, "; "))
	}

	ev.Infof("steward", "started (%d of %d fix rounds used)", pol.FixRoundsUsed, pol.FixRoundsMax)
	it.status(forge.StatusPending, "steward is working")
	var answer roles.StewardResult
	if esc, err := it.agent(runner.RoleSteward, "steward", roles.Schema(runner.RoleSteward), &answer); err != nil {
		return it.fail(err)
	} else if esc != "" {
		return it.needsPerson(esc)
	}
	// The steward had a shell next to the work directory, and no agent runs
	// after it. What decides about its fix must still be what firehose wrote.
	if err := it.work.verify(); err != nil {
		return it.fail(err)
	}
	changed, err := it.run.Changed(ctx)
	if err != nil {
		return it.fail(err)
	}
	rec := fixRec{Move: answer.Move, Summary: strings.TrimSpace(answer.Summary), CommitMessage: strings.TrimSpace(answer.CommitMessage), Changed: orEmpty(changed)}
	if err := it.work.put(fileFix, rec); err != nil {
		return it.fail(err)
	}
	ev.Infof("steward", "move: %s%s", rec.Move, filesNote(changed))
	ev.Infof("steward", "%s", rec.Summary)
	if it.DryRun && len(changed) > 0 {
		ev.Infof("steward", "changed: %s", strings.Join(changed, ", "))
	}

	if rec.Move == moveEscalate {
		return it.needsPerson("steward: " + rec.Summary)
	}
	return it.push(rec, pol.FixRoundsUsed)
}

// cannotPush lists what forbids any steward fix on this merge request,
// whatever the fix would be.
func (it *iteration) cannotPush(mr mrRec, used int) []string {
	var out []string
	if mr.SwitchedOff.NoSteward {
		out = append(out, "steward fixes are switched off for this merge request")
	}
	if max := it.policy.MaxEditRounds(); used >= max {
		out = append(out, fmt.Sprintf("fix rounds exhausted (%d of %d used)", used, max))
	}
	if mr.HasConflicts {
		out = append(out, "merge request has conflicts")
	}
	return out
}

// push checks the steward's fix and, outside observe mode, commits and
// pushes it. The agent never commits: firehose commits exactly the paths it
// checked. The next iteration is for the new commit.
func (it *iteration) push(rec fixRec, used int) *end {
	ctx, ev := it.ctx, it.Events
	// The approver and the steward took time. What a person switched off
	// meanwhile holds for the push.
	mr, _, e := it.live()
	if e != nil {
		return e
	}
	changed := rec.Changed
	if len(changed) == 0 {
		return it.needsPerson("steward chose to fix but changed no files")
	}
	blocked := it.cannotPush(mr, used)
	deny := append(append([]string{}, it.policy.Agents.Steward.Paths.Deny...), it.policy.ProtectedGlobs()...)
	if bad := workspace.CheckPaths(changed, it.policy.Agents.Steward.Paths.Allow, deny); len(bad) > 0 {
		blocked = append(blocked, "edits outside the allowed paths: "+strings.Join(bad, ", "))
	}
	if err := it.Scrubber.CheckFiles(it.run.Worktree, changed); err != nil {
		blocked = append(blocked, err.Error())
	}
	msg := fmt.Sprintf("%s\n\n%s: round %d\n", rec.CommitMessage, stewardTrailer, used+1)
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
	return &end{result: Pushed, newSHA: newSHA, reason: "run again for " + short(newSHA)}
}

// stewardCommits returns the fixes the steward has pushed to this merge
// request, newest first. They are in the history of the branch, so nothing
// about them has to be remembered anywhere else.
func (it *iteration) stewardCommits(base string) ([]string, error) {
	return it.repo.TrailerCommits(it.ctx, base, it.head, stewardTrailer)
}
