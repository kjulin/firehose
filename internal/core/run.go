// Package core is the firehose state machine: one iteration on one change
// request. It owns every decision with blast radius (tier, eligibility, path
// checks, the SHA invariant) and delegates the fallible work to agents.
package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/kjulin/firehose/internal/classify"
	"github.com/kjulin/firehose/internal/config"
	"github.com/kjulin/firehose/internal/diff"
	"github.com/kjulin/firehose/internal/events"
	"github.com/kjulin/firehose/internal/forge"
	"github.com/kjulin/firehose/internal/render"
	"github.com/kjulin/firehose/internal/roles"
	"github.com/kjulin/firehose/internal/runner"
	"github.com/kjulin/firehose/internal/secrets"
	"github.com/kjulin/firehose/internal/workspace"
)

// Result is how an iteration ended.
type Result string

const (
	Pushed    Result = "PUSHED"    // steward pushed a fix; run again for the new SHA
	Approved  Result = "APPROVED"  // approval stamped
	Merged    Result = "MERGED"    // approval stamped and merged
	Escalated Result = "ESCALATED" // a human is needed
	Skipped   Result = "SKIPPED"   // firehose does not apply to this MR
	// Superseded means the head is no longer the commit this iteration was
	// for. Nothing was pushed, approved or merged; run again for the new head.
	Superseded Result = "SUPERSEDED"
)

// Outcome is the result of one iteration.
type Outcome struct {
	Result  Result
	Observe bool   // nothing was pushed, approved or merged; Result is what would have happened
	Reason  string // one line
	SHA     string // head SHA the iteration ran on
	NewSHA  string // set for Pushed
	RunDir  string // kept run directory, when it was kept
}

// ExitCode maps an outcome to the process exit code.
func (o Outcome) ExitCode() int {
	switch {
	case o.Result == Escalated:
		return 20
	case o.Result == Pushed && !o.Observe, o.Result == Superseded:
		return 10
	}
	return 0
}

// errSuperseded stops an iteration whose head SHA is no longer the head. Run
// turns it into the Superseded result: a moved head is a normal event.
var errSuperseded = errors.New("superseded: the merge request head changed")

const stewardTrailer = "Firehose-Steward"

// Deps is everything an iteration needs.
type Deps struct {
	Forge     forge.Forge
	Runners   map[string]runner.Runner
	Workspace *workspace.Manager
	Operator  *config.Operator
	Events    *events.Emitter
	Scrubber  *secrets.Scrubber // values that must never leave through a comment or a push

	// LocalPolicy, when set, is used instead of .firehose.yml on the target
	// branch. It is the operator's own file, so it is as trusted as the
	// operator config. Prompt overrides are then read relative to its directory.
	LocalPolicy     []byte
	LocalPolicyPath string

	// DryRun makes the run invisible to everyone else: nothing is written to
	// the forge (no comments, findings, approvals, merges or pushes) and no
	// hook runs. What would have been posted is printed instead. Because no
	// state is recorded on the merge request, every dry run starts from scratch.
	DryRun bool

	CommitName   string
	CommitEmail  string
	ForgeHost    string        // never allowed on the steward's network allowlist
	DenyRead     []string      // absolute paths the steward must not read
	PollInterval time.Duration // CI polling; default 10s
	NoneGrace    time.Duration // how long to wait for a pipeline to appear; default 30s
	AgentTimeout time.Duration // per agent call; default 30m
	KeepRun      bool          // keep the run directory even on success
	LogDir       string        // where agent transcripts go; the run directory's logs/ when empty
}

type iteration struct {
	Deps
	agentRuns int // agent calls so far, for transcript names
	ctx       context.Context
	ref       forge.ChangeRef
	cr        forge.ChangeRequest
	self      string
	policy    *config.RepoPolicy
	repo      *workspace.Repo
	run       *workspace.Run
	remote    forge.GitRemote
	base      string
	st        *State
	prior     float64         // spend recorded on other SHAs of this MR
	seen      []forge.Comment // the comments as last read
	ciSeen    forge.CIState   // the CI state as last read; empty before the CI wait
	statusSet bool            // a commit status was written for this commit, so the run must leave a final one
	round     int             // which review of this MR this is, counting reviews of earlier commits; 1 for the first
	over      Overrides
	observe   bool
	started   time.Time
	newHead   string            // where the head went, when the iteration was superseded and it is known
	files     map[string]string // context files; the copy on disk is rebuilt from this before every agent
}

// Run performs one iteration for the current head of the change request.
func Run(ctx context.Context, d Deps, ref forge.ChangeRef) (out Outcome, err error) {
	if d.PollInterval == 0 {
		d.PollInterval = 10 * time.Second
	}
	if d.AgentTimeout == 0 {
		d.AgentTimeout = 30 * time.Minute
	}
	if d.Scrubber == nil {
		d.Scrubber = secrets.NewScrubber()
	}
	d.Forge = scrubbingForge{d.Forge, d.Scrubber}
	if d.DryRun {
		d.Forge = readOnlyForge{d.Forge}
	}
	it := &iteration{Deps: d, ctx: ctx, ref: ref, observe: d.DryRun || d.Operator.ObserveMode(), started: time.Now()}

	unlock, err := d.Workspace.LockMR(ref.Project, ref.IID)
	if err != nil {
		return out, fmt.Errorf("another firehose run is active on this merge request: %w", err)
	}
	defer unlock()

	out, err = it.iterate()
	// The forge refuses a finding, an approval or a merge for a commit that is
	// no longer the head; that is the same event.
	if errors.Is(err, errSuperseded) || errors.Is(err, forge.ErrSHAMismatch) {
		d.Events.Verbosef("firehose", "stopped: %v", err)
		out.Result, out.Reason, err = Superseded, it.movedTo(out.SHA), nil
		// Keep what the run learned for this commit: the agent cost counts
		// towards the budget, and the status comment must not stay "In progress".
		if it.st != nil && it.run != nil {
			it.st.Superseded = true
			it.st.Result, it.st.Reason, it.st.Observe = Superseded, out.Reason, false
			if serr := it.save(); serr != nil {
				d.Events.Verbosef("firehose", "could not record the superseded state: %v", serr)
			}
		}
	}
	it.finalStatus(out, err)
	if it.run != nil {
		keep := d.KeepRun || err != nil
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
	if out.Observe && d.DryRun {
		msg = "DRY RUN  would be " + msg
	} else if out.Observe {
		msg = "OBSERVE  would be " + msg
	} else if d.DryRun {
		msg = "DRY RUN  " + msg
	}
	if out.Reason != "" {
		msg += "  " + out.Reason
	}
	d.Events.Result(msg, map[string]any{"result": out.Result, "observe": out.Observe, "sha": out.SHA, "new_sha": out.NewSHA})
	return out, nil
}

// status shows where the iteration stands in the checks of the head commit.
// It is a convenience for people: a failure to write it never stops the run.
func (it *iteration) status(state forge.StatusState, text string) {
	it.writeStatus(it.ctx, state, text)
}

func (it *iteration) writeStatus(ctx context.Context, state forge.StatusState, text string) {
	if it.st == nil {
		return
	}
	err := it.Forge.SetStatus(ctx, it.ref, it.st.SHA, forge.CommitStatus{State: state, Description: text, URL: it.cr.URL})
	if err != nil {
		it.Events.Verbosef("firehose", "could not set the commit status: %v", err)
		return
	}
	it.statusSet = true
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

// movedTo is the reason line of a superseded iteration that ran for head.
func (it *iteration) movedTo(head string) string {
	now := it.newHead
	if now == "" {
		if live, err := it.Forge.GetChange(it.ctx, it.ref); err == nil && live.HeadSHA != head {
			now = live.HeadSHA
		}
	}
	if now == "" {
		return fmt.Sprintf("the head is no longer %s; run again", short(head))
	}
	return fmt.Sprintf("the head moved from %s to %s; run again", short(head), short(now))
}

func (it *iteration) iterate() (Outcome, error) {
	ctx, ev := it.ctx, it.Events
	var err error
	if it.cr, err = it.Forge.GetChange(ctx, it.ref); err != nil {
		return Outcome{}, err
	}
	cr := it.cr
	head := cr.HeadSHA
	out := Outcome{SHA: head}
	ev.Infof("firehose", "%s!%d @ %s  %q", it.ref.Project, it.ref.IID, short(head), cr.Title)
	if cr.State != forge.StateOpen {
		return it.skip(out, "merge request is "+string(cr.State))
	}
	if cr.SourceProject != "" && cr.SourceProject != it.ref.Project {
		return it.skip(out, "merge requests from forks are not supported")
	}
	if it.self, err = it.Forge.Self(ctx); err != nil {
		return out, err
	}
	if it.remote, err = it.Forge.GitRemote(ctx, it.ref.Project); err != nil {
		return out, err
	}
	if it.repo, err = it.Workspace.Open(ctx, it.ref.Project, it.remote); err != nil {
		return out, err
	}
	// Right after a push the forge's API can still report the previous head.
	// The branch was fetched a moment ago; if it is elsewhere, this head is
	// already stale and no agent should run on it. This comes before the
	// check below: after a force-push the stale head may not have been
	// fetched at all.
	if tip, err := it.repo.Resolve(ctx, "refs/heads/"+cr.SourceBranch); err == nil && tip != head {
		it.newHead = tip
		return out, fmt.Errorf("%w: the forge reports %s, the branch %s is at %s", errSuperseded, short(head), cr.SourceBranch, short(tip))
	}
	if !it.repo.Has(ctx, head) {
		return out, fmt.Errorf("head %s is not in the repository after fetch", short(head))
	}

	// Policy comes from the target branch, never from the MR.
	target := "refs/heads/" + cr.TargetBranch
	raw, source := it.LocalPolicy, it.LocalPolicyPath+" (local file, used instead of the target branch)"
	if raw == nil {
		source = fmt.Sprintf("%s from %s", config.PolicyFile, cr.TargetBranch)
		raw, err = it.repo.ReadFile(ctx, target, config.PolicyFile)
		if errors.Is(err, fs.ErrNotExist) {
			return it.skip(out, fmt.Sprintf("no %s on %s (use --policy to run with a local policy file)", config.PolicyFile, cr.TargetBranch))
		} else if err != nil {
			return out, err
		}
	}
	if it.policy, err = config.ParsePolicy(raw); err != nil {
		return out, err
	}
	if err = classify.Validate(it.policy); err != nil {
		return out, fmt.Errorf("policy: %w", err)
	}
	ev.Infof("config", "%s", source)
	if it.DryRun {
		ev.Infof("config", "dry run: nothing is written to the merge request")
	} else if it.observe {
		ev.Infof("config", "observe mode: nothing will be pushed, approved or merged")
	}

	if it.base, err = it.repo.MergeBase(ctx, target, head); err != nil {
		return out, err
	}
	df, err := diff.FromGit(ctx, it.repo.GitDir, it.base, head)
	if err != nil {
		return out, err
	}
	facts := classify.ComputeFacts(df, classify.Meta{Author: cr.Author, Labels: cr.Labels, TargetBranch: cr.TargetBranch, Draft: cr.Draft}, it.policy)
	if on, err := classify.Enabled(it.policy, facts); err != nil {
		return out, fmt.Errorf("enabled_when: %w", err)
	} else if !on {
		// A dry run with a local policy is someone trying a policy out, often
		// on a merge request that has no opt-in label yet.
		if !it.DryRun || it.LocalPolicy == nil {
			return it.skip(out, "enabled_when is false for this merge request")
		}
		ev.Infof("config", "enabled_when is false: a real run would skip this merge request; continuing because this is a dry run with --policy")
	}

	comments, err := it.Forge.ListComments(ctx, it.ref)
	if err != nil {
		return out, err
	}
	it.seen = comments
	if it.over, err = parseOverrides(ctx, it.Forge, cr, comments, it.self); err != nil {
		return out, err
	}
	if it.over.Off {
		return it.skip(out, "switched off for this merge request")
	}
	states := loadStates(comments, it.self)
	for sha, s := range states {
		if sha != head {
			it.prior += s.CostUSD
		}
	}
	it.st = states[head]
	if it.st == nil {
		it.st = &State{V: 1, SHA: head}
	}
	if (it.st.Result == Approved || it.st.Result == Merged) && !it.st.Observe {
		return Outcome{SHA: head, Result: it.st.Result, Reason: "already done for this commit"}, nil
	}
	// A rerun on the same SHA redoes the steward and approver from scratch.
	it.st.Steward, it.st.Approver, it.st.Result, it.st.Reason = nil, nil, "", ""
	it.st.Superseded = false // it is the head again
	it.st.Observe = it.observe
	it.supersedeOlder(states)
	it.status(forge.StatusPending, "classifying")

	if it.run, err = it.repo.NewRun(ctx, head); err != nil {
		return out, err
	}
	if err = os.MkdirAll(filepath.Join(it.run.Root, "logs"), 0o700); err != nil {
		return out, err
	}
	patch, err := it.repo.Patch(ctx, it.base, head)
	if err != nil {
		return out, err
	}
	if err = it.writeContext(map[string]string{
		"mr.md":       renderMR(cr),
		"diff.patch":  string(patch),
		"comments.md": renderComments(comments, it.self),
	}); err != nil {
		return out, err
	}

	// ---- Classify: rules are recomputed every run; the agent can only raise.
	res, err := classify.Evaluate(it.policy, facts)
	if err != nil {
		return out, err
	}
	it.st.Rules = nil
	var hits []string
	for _, f := range res.Fired {
		it.st.Rules = append(it.st.Rules, RuleHit{ID: f.ID, Tier: f.Tier, Reason: f.Reason})
		hits = append(hits, fmt.Sprintf("%s (%s)", f.ID, f.Tier))
	}
	ev.Infof("classify", "rules: %s", strings.Join(hits, ", "))
	tier := res.Tier
	it.st.Tier = tier
	if err = it.writeClassification(); err != nil {
		return out, err
	}
	if it.policy.Classifier.AgentPass {
		if it.st.AgentPass == nil {
			var cres roles.ClassifierResult
			if esc, err := it.agent(runner.RoleClassifier, "classify", roles.ClassifierSchema(it.policy.Tiers), &cres); err != nil {
				return out, err
			} else if esc != "" {
				return it.escalate(out, esc)
			}
			it.st.AgentPass = &AgentPass{Tier: cres.Tier, Reasons: cres.Reasons}
		}
		raised := it.policy.Raise(tier, it.st.AgentPass.Tier)
		if raised != tier {
			ev.Infof("classify", "agent pass: raised to %s: %s", raised, oneLine(strings.Join(it.st.AgentPass.Reasons, "; ")))
		} else {
			ev.Infof("classify", "agent pass: no change")
			it.st.AgentPass.Reasons = nil
		}
		tier = raised
		it.st.Tier = tier
	}
	ev.Infof("classify", "tier %s", tier)
	if it.st.Policy, err = it.checkPolicyChange(df, head); err != nil {
		return out, err
	}
	if pc := it.st.Policy; pc != nil {
		ev.Infof("policy", "%s", pc.Summary)
		for _, f := range pc.Failures {
			ev.Infof("policy", "  %s", oneLine(f))
		}
		if err = it.writeContext(map[string]string{"policy-check.md": pc.render()}); err != nil {
			return out, err
		}
	}
	if err = it.writeClassification(); err != nil {
		return out, err
	}
	if err = it.save(); err != nil {
		return out, err
	}

	// ---- Review: once per SHA. A later round is told what changed since the
	// last one, so that it does not review the whole change from scratch.
	if err = it.reviewRound(states, head); err != nil {
		return out, err
	}
	if it.st.Review == nil {
		it.status(forge.StatusPending, "reviewing")
		var rres roles.ReviewResult
		if esc, err := it.agent(runner.RoleReviewer, "review", roles.Schema(runner.RoleReviewer), &rres); err != nil {
			return out, err
		} else if esc != "" {
			return it.escalate(out, esc)
		}
		if rres.Findings == nil {
			rres.Findings = []forge.Finding{}
		}
		it.st.Review = &Review{Summary: rres.Summary, Findings: rres.Findings}
		it.st.Base = it.base
		it.st.Truncated = workspace.Truncated(patch)
		if err = it.postFindings(comments); err != nil {
			it.st.Review = nil // threads are incomplete: a rerun on this commit must review and post again
			return out, err
		}
		if it.DryRun {
			ev.Infof("review", "%s", countBySeverity(rres.Findings))
		} else {
			ev.Infof("review", "%s posted", countBySeverity(rres.Findings))
		}
		if rres.Summary != "" {
			ev.Infof("review", "%s", strings.TrimSpace(rres.Summary))
		}
		if err = it.save(); err != nil {
			return out, err
		}
	} else {
		ev.Infof("review", "already reviewed: %s", countBySeverity(it.st.Review.Findings))
	}
	fj, _ := json.MarshalIndent(it.st.Review, "", "  ")
	if err = it.writeContext(map[string]string{"findings.json": string(fj)}); err != nil {
		return out, err
	}

	// ---- Wait for CI on this SHA.
	it.status(forge.StatusPending, "waiting for CI")
	ci, err := it.waitCI()
	if err != nil {
		return out, err
	}
	it.ciSeen = ci.State

	// Humans may have commented while CI ran.
	if comments, err = it.Forge.ListComments(ctx, it.ref); err != nil {
		return out, err
	}
	it.seen = comments
	if it.cr, err = it.Forge.GetChange(ctx, it.ref); err != nil {
		return out, err
	}
	if it.cr.HeadSHA != head {
		it.newHead = it.cr.HeadSHA
		return out, errSuperseded
	}
	if it.over, err = parseOverrides(ctx, it.Forge, it.cr, comments, it.self); err != nil {
		return out, err
	}
	if it.over.Off {
		return it.skip(out, "switched off for this merge request")
	}
	used, err := it.repo.CountTrailer(ctx, it.base, head, stewardTrailer)
	if err != nil {
		return out, err
	}
	if err = it.writeContext(map[string]string{
		"ci.md":       renderCI(ci),
		"comments.md": renderComments(comments, it.self),
		"policy.md":   it.renderPolicy(used),
	}); err != nil {
		return out, err
	}

	// ---- Steward, then approver. At most one rejection round per SHA.
	for round := 1; ; round++ {
		var sres roles.StewardResult
		ev.Infof("steward", "started (%d of %d fix rounds used)", used, it.policy.MaxEditRounds())
		it.status(forge.StatusPending, "steward is working")
		if esc, err := it.agent(runner.RoleSteward, "steward", roles.Schema(runner.RoleSteward), &sres); err != nil {
			return out, err
		} else if esc != "" {
			return it.escalate(out, esc)
		}
		it.st.Steward = &StewardRec{Move: sres.Move, Summary: sres.Summary}
		changed, err := it.run.Changed(ctx)
		if err != nil {
			return out, err
		}
		ev.Infof("steward", "move: %s%s", sres.Move, filesNote(changed))
		if sres.Summary != "" {
			ev.Infof("steward", "%s", strings.TrimSpace(sres.Summary))
		}
		if it.DryRun && len(changed) > 0 {
			ev.Infof("steward", "changed: %s", strings.Join(changed, ", "))
		}

		switch sres.Move {
		case "fix":
			return it.fix(out, sres, changed, used)
		case "escalate":
			return it.escalate(out, "steward: "+orDefault(strings.TrimSpace(sres.Summary), "no reason given"))
		case "propose":
		default:
			return it.escalate(out, fmt.Sprintf("steward returned an unknown move %q", sres.Move))
		}
		if round > 1 {
			return it.escalate(out, "steward proposed approval again after a rejection without changing anything")
		}
		// The approver must judge the commit, not whatever the steward left in
		// the checkout (edits, build output).
		if len(changed) > 0 {
			ev.Infof("gate", "steward proposed approval but left %d changed files; they are discarded", len(changed))
		}
		if err = it.run.Reset(ctx); err != nil {
			return out, err
		}
		// The approver judges what the steward left open against the steward's
		// own account of it; comments.md was rendered before the steward ran.
		if err = it.writeContext(map[string]string{"proposal.md": sres.Summary}); err != nil {
			return out, err
		}

		// Deterministic eligibility. No agent call if a hard condition fails.
		hard, aboveCeiling := it.eligibility(ci, comments, tier)
		if len(hard) > 0 {
			ev.Infof("gate", "not eligible for approval: %s", strings.Join(hard, "; "))
			return it.escalate(out, "not eligible for approval: "+strings.Join(hard, "; "))
		}
		approveCeil, mergeCeil := config.EffectiveCeilings(it.policy, it.Operator)
		if aboveCeiling {
			ev.Infof("gate", "tier %s is above the approve ceiling (%s): the approver's verdict is advisory", tier, orDefault(approveCeil, "none"))
		} else {
			ev.Infof("gate", "eligible: tier %s within approve ceiling %s, CI %s, SHA %s", tier, approveCeil, ci.State, short(head))
		}

		it.status(forge.StatusPending, "approver is judging")
		var ares roles.ApproverResult
		if esc, err := it.agent(runner.RoleApprover, "approver", roles.Schema(runner.RoleApprover), &ares); err != nil {
			return out, err
		} else if esc != "" {
			return it.escalate(out, esc)
		}
		it.st.Approver = &ApproverRec{Verdict: ares.Verdict, Reasons: ares.Reasons, Fixable: ares.Fixable}
		ev.Infof("approver", "verdict: %s%s", ares.Verdict, reasonsNote(ares.Reasons))

		switch ares.Verdict {
		case "approve":
			if aboveCeiling {
				return it.escalate(out, fmt.Sprintf("tier %s needs a human approval; firehose's approver would approve", tier))
			}
			return it.approve(out, ci, tier, mergeCeil)
		case "reject":
			if !ares.Fixable {
				return it.escalate(out, "approver rejected and a human decision is needed: "+strings.Join(ares.Reasons, "; "))
			}
			if err = it.save(); err != nil {
				return out, err
			}
			delete(it.files, "proposal.md") // for the approver only
			rej := "# The approver rejected your approval proposal\n\nFix these or escalate. You cannot propose again for this commit.\n\n- " + strings.Join(ares.Reasons, "\n- ") + "\n"
			if err = it.writeContext(map[string]string{"rejection.md": rej}); err != nil {
				return out, err
			}
			continue
		default:
			return it.escalate(out, "approver escalated: "+orDefault(strings.Join(ares.Reasons, "; "), "no reason given"))
		}
	}
}

// reviewRound sets it.round from the reviews recorded for earlier commits of
// this merge request, and writes the diff since the closest reviewed ancestor
// of head as a context file. After a force-push no reviewed commit may be an
// ancestor; the round still counts, and the file is left out. A commit that
// was reviewed against another base (the target branch was merged in, or the
// merge request was retargeted) is no starting point either: the diff from it
// to head is not the unreviewed part of the merge request. Nor is a commit
// whose review saw a truncated diff.patch. When the diff since the last review
// is itself truncated, the file is left out: the reviewer must not take the
// lines that were cut off for lines it has reviewed.
func (it *iteration) reviewRound(states map[string]*State, head string) error {
	it.round = 1
	last, dist := "", 0
	for sha, s := range states {
		if sha == head || s.Review == nil {
			continue
		}
		it.round++
		if s.Base != it.base || s.Truncated {
			continue
		}
		if n, ok := it.repo.CommitsSince(it.ctx, sha, head); ok && (last == "" || n < dist) {
			last, dist = sha, n
		}
	}
	if last == "" {
		return nil
	}
	patch, err := it.repo.Patch(it.ctx, last, head)
	if err != nil {
		return err
	}
	if workspace.Truncated(patch) {
		it.Events.Infof("review", "round %d: the diff since %s is truncated and is left out", it.round, short(last))
		return nil
	}
	it.Events.Infof("review", "round %d: last reviewed at %s, %d commit(s) since", it.round, short(last), dist)
	return it.writeContext(map[string]string{"since-last-review.patch": string(patch)})
}

// eligibility is the deterministic gate in front of the approver. hard lists
// conditions that block approval outright; aboveCeiling means only the tier
// ceiling stands in the way, so the approver may still give an advisory verdict.
func (it *iteration) eligibility(ci forge.CIStatus, comments []forge.Comment, tier string) (hard []string, aboveCeiling bool) {
	if it.policy.RequireCIGreen() && ci.State != forge.CIGreen {
		hard = append(hard, fmt.Sprintf("CI is %s, not green", ci.State))
	}
	if it.st.Policy != nil && !it.st.Policy.OK {
		hard = append(hard, "the changed firehose policy does not pass its own checks")
	}
	if it.cr.Draft {
		hard = append(hard, "merge request is a draft")
	}
	if it.cr.HasConflicts {
		hard = append(hard, "merge request has conflicts")
	}
	if n := len(unresolvedHumanThreads(comments, it.self)); n > 0 {
		hard = append(hard, fmt.Sprintf("%d unresolved review thread(s) from people", n))
	}
	approveCeil, _ := config.EffectiveCeilings(it.policy, it.Operator)
	aboveCeiling = it.over.NoApprove || !it.policy.WithinCeiling(tier, approveCeil)
	return
}

// fix validates the steward's edits and, outside observe mode, commits and
// pushes them. The agent never commits: the harness commits exactly the paths
// it checked.
func (it *iteration) fix(out Outcome, sres roles.StewardResult, changed []string, used int) (Outcome, error) {
	ctx, ev := it.ctx, it.Events
	head := it.cr.HeadSHA
	if len(changed) == 0 {
		return it.escalate(out, "steward chose to fix but changed no files")
	}
	var blocked []string
	if it.over.NoSteward {
		blocked = append(blocked, "steward fixes are switched off for this merge request")
	}
	if max := it.policy.MaxEditRounds(); used >= max {
		blocked = append(blocked, fmt.Sprintf("fix rounds exhausted (%d of %d used)", used, max))
	}
	deny := append(append([]string{}, it.policy.Agents.Steward.Paths.Deny...), it.policy.ProtectedGlobs()...)
	if bad := workspace.CheckPaths(changed, it.policy.Agents.Steward.Paths.Allow, deny); len(bad) > 0 {
		blocked = append(blocked, "edits outside the allowed paths: "+strings.Join(bad, ", "))
	}
	if it.cr.HasConflicts {
		blocked = append(blocked, "merge request has conflicts")
	}
	if err := it.Scrubber.CheckFiles(it.run.Worktree, changed); err != nil {
		blocked = append(blocked, err.Error())
	}
	msg := strings.TrimSpace(sres.CommitMessage)
	if msg == "" {
		msg = "Apply firehose steward fixes"
	}
	msg += fmt.Sprintf("\n\n%s: round %d\n", stewardTrailer, used+1)
	if err := it.Scrubber.Check("commit message", []byte(msg)); err != nil {
		blocked = append(blocked, err.Error())
	}
	if len(blocked) > 0 {
		ev.Infof("gate", "fix refused: %s", strings.Join(blocked, "; "))
		return it.escalate(out, "steward fix refused: "+strings.Join(blocked, "; "))
	}
	ev.Infof("gate", "paths allowed, fix round %d of %d", used+1, it.policy.MaxEditRounds())

	if it.observe {
		out.Result, out.Reason = Pushed, fmt.Sprintf("%d files", len(changed))
		return out, it.finish(out)
	}
	newSHA, err := it.run.Commit(ctx, changed, msg, it.CommitName, it.CommitEmail)
	if err != nil {
		return out, err
	}
	// The push is a compare-and-swap on the branch: it fails if the head moved.
	if err = it.run.Push(ctx, it.remote, it.cr.SourceBranch, head); err != nil {
		if errors.Is(err, workspace.ErrRemoteMoved) {
			return out, fmt.Errorf("%w: %v", errSuperseded, err)
		}
		return out, err
	}
	ev.Infof("push", "%s pushed to %s", short(newSHA), it.cr.SourceBranch)
	it.st.Steward.Pushed = newSHA
	out.Result, out.NewSHA, out.Reason = Pushed, newSHA, "run again for "+short(newSHA)
	return out, it.finish(out)
}

// approve stamps the approval and merges when the tier allows it.
//
// The steward and the approver may have run for a long time since the merge
// request was last read. So immediately before, the head, the overrides and
// the gate are checked again on fresh data: a person who switched firehose
// off, opened a thread or made the merge request a draft in the meantime
// stops it. The forge is given the expected SHA so that it refuses if someone
// pushes after that.
func (it *iteration) approve(out Outcome, ci forge.CIStatus, tier, mergeCeil string) (Outcome, error) {
	ctx, ev := it.ctx, it.Events
	head := out.SHA
	if it.observe {
		out.Result = Approved
		if !it.over.NoMerge && it.policy.WithinCeiling(tier, mergeCeil) {
			out.Result = Merged
		}
		return out, it.finish(out)
	}
	live, err := it.Forge.GetChange(ctx, it.ref)
	if err != nil {
		return out, err
	}
	if live.HeadSHA != head || it.st.SHA != head {
		it.newHead = live.HeadSHA
		return out, errSuperseded
	}
	comments, err := it.Forge.ListComments(ctx, it.ref)
	if err != nil {
		return out, err
	}
	it.seen = comments
	it.cr = live
	// A command whose author cannot be verified stops the approval: it may be
	// an "off" from someone who is allowed to set it.
	if it.over, err = parseOverrides(ctx, it.Forge, live, comments, it.self); err != nil {
		return out, err
	}
	// Unlike the earlier skips, these two come after the agents ran: their
	// cost is recorded and the status comment does not stay "In progress".
	if it.over.Off {
		out.Result, out.Reason = Skipped, "switched off for this merge request"
		return out, it.finish(out)
	}
	if live.State != forge.StateOpen {
		out.Result, out.Reason = Skipped, "merge request is "+string(live.State)
		return out, it.finish(out)
	}
	hard, above := it.eligibility(ci, comments, tier)
	if above {
		hard = append(hard, "approval was switched off for this merge request")
	}
	if len(hard) > 0 {
		return it.escalate(out, "not approved, the merge request changed while firehose ran: "+strings.Join(hard, "; "))
	}
	merge := !it.over.NoMerge && it.policy.WithinCeiling(tier, mergeCeil)

	if err = it.Forge.Approve(ctx, it.ref, head); err != nil {
		switch {
		case errors.Is(err, forge.ErrSHAMismatch):
			return out, fmt.Errorf("%w: %v", errSuperseded, err)
		case errors.Is(err, forge.ErrRefused):
			// A forge may also refuse because the head moved after the check
			// above; that is a superseded run, not something for a person.
			if now, gerr := it.Forge.GetChange(ctx, it.ref); gerr == nil && now.HeadSHA != head {
				it.newHead = now.HeadSHA
				return out, fmt.Errorf("%w: %v", errSuperseded, err)
			}
			// Running again would pay for the agents and fail the same way.
			ev.Infof("approve", "refused: %v", err)
			return it.escalate(out, "the forge refused firehose's approval: "+oneLine(err.Error()))
		}
		return out, err
	}
	ev.Infof("approve", "approved %s as %s", short(head), it.self)
	out.Result = Approved
	if merge {
		switch err = it.Forge.Merge(ctx, it.ref, head); {
		case err == nil:
			ev.Infof("merge", "merged %s (tier %s within merge ceiling %s)", short(head), tier, mergeCeil)
			out.Result = Merged
		case errors.Is(err, forge.ErrSHAMismatch):
			// The approval is already on the merge request and cannot be
			// withdrawn here, so this is not a clean Superseded.
			ev.Infof("merge", "approved but not merged: %v", err)
			return it.escalate(out, fmt.Sprintf("approved %s, then the head moved before the merge; the approval is still on the merge request", short(head)))
		default:
			ev.Infof("merge", "approved but not merged: %v", err)
			out.Reason = "merge failed: " + oneLine(err.Error())
		}
	} else {
		ev.Infof("merge", "not merging: tier %s is above the merge ceiling (%s)", tier, orDefault(mergeCeil, "none"))
	}
	return out, it.finish(out)
}

func (it *iteration) skip(out Outcome, reason string) (Outcome, error) {
	out.Result, out.Reason = Skipped, reason
	return out, nil
}

// escalate posts the reason, notifies the configured people and ends the run.
func (it *iteration) escalate(out Outcome, reason string) (Outcome, error) {
	out.Result, out.Reason = Escalated, headline(reason)
	if err := it.finish(out); err != nil {
		return out, err
	}
	var who []string
	for _, m := range it.policy.Escalation.Mention {
		switch m {
		case "author":
			who = append(who, it.cr.Author)
		case "reviewers":
			who = append(who, it.cr.Reviewers...)
		case "codeowners":
			it.Events.Verbosef("result", "escalation.mention: codeowners is not supported yet")
		default:
			who = append(who, strings.TrimPrefix(m, "@"))
		}
	}
	slices.Sort(who)
	who = slices.DeleteFunc(slices.Compact(who), func(u string) bool { return u == "" || u == it.self })
	// Observe mode never pings anyone.
	body := render.EscalationComment(render.Escalation{SHA: short(out.SHA), Headline: out.Reason, Detail: reason, Mention: who, Quiet: it.observe})
	// Agent-written text must not be able to open an HTML comment.
	body = strings.ReplaceAll(body, "<!--", "&lt;!--") + fmt.Sprintf("\n<!-- %s -->", escalationKey(out.SHA))
	if err := it.Forge.UpsertComment(it.ctx, it.ref, escalationKey(out.SHA), body); err != nil {
		return out, err
	}
	if hook := it.Operator.EscalationHook; hook != "" && !it.observe {
		cmd := exec.CommandContext(it.ctx, "sh", "-c", hook)
		cmd.Env = append(secrets.CleanEnv(os.Environ(), []string{it.Operator.Forge.TokenEnv}, nil),
			"FIREHOSE_MR_URL="+it.cr.URL, "FIREHOSE_REASON="+out.Reason,
			"FIREHOSE_PROJECT="+it.ref.Project, fmt.Sprintf("FIREHOSE_MR=%d", it.ref.IID), "FIREHOSE_SHA="+out.SHA)
		if b, err := cmd.CombinedOutput(); err != nil {
			it.Events.Infof("result", "escalation hook failed: %v: %s", err, oneLine(string(b)))
		}
	}
	return out, nil
}

// finish records the result in the status comment.
func (it *iteration) finish(out Outcome) error {
	it.st.Result, it.st.Reason, it.st.Observe = out.Result, out.Reason, it.observe
	// What this run saw, so that a watcher starts another only when it changed.
	it.st.Input, it.st.CI = input(it.cr, it.seen, it.self), string(it.ciSeen)
	return it.save()
}

func (it *iteration) save() error {
	return it.Forge.UpsertComment(it.ctx, it.ref, statusKey(it.st.SHA), it.st.render())
}

// supersedeOlder collapses the status comments of earlier SHAs.
func (it *iteration) supersedeOlder(states map[string]*State) {
	for sha, s := range states {
		if sha == it.st.SHA || s.Superseded {
			continue
		}
		s.Superseded = true
		if err := it.Forge.UpsertComment(it.ctx, it.ref, statusKey(sha), s.render()); err != nil {
			it.Events.Verbosef("firehose", "could not mark %s superseded: %v", short(sha), err)
		}
	}
}

// writeContext records context files. They reach the disk in syncContext.
func (it *iteration) writeContext(files map[string]string) error {
	if it.files == nil {
		it.files = map[string]string{}
	}
	for name, body := range files {
		it.files[name] = body
	}
	return nil
}

// syncContext rebuilds context/ from memory. An earlier agent (the steward has
// a shell) may have edited, added or replaced files there; nothing it left
// behind survives to the next agent.
func (it *iteration) syncContext() error {
	if err := it.run.ResetContext(); err != nil {
		return err
	}
	for name, body := range it.files {
		if err := it.run.WriteContext(name, []byte(body)); err != nil {
			return err
		}
	}
	return nil
}

func (it *iteration) writeClassification() error {
	b, _ := json.MarshalIndent(map[string]any{
		"tier": it.st.Tier, "tiers_lowest_to_highest": it.policy.Tiers,
		"fired_rules": it.st.Rules, "agent_pass": it.st.AgentPass,
	}, "", "  ")
	return it.writeContext(map[string]string{"classification.json": string(b)})
}

func (it *iteration) renderPolicy(used int) string {
	approveCeil, mergeCeil := config.EffectiveCeilings(it.policy, it.Operator)
	sp := it.policy.Agents.Steward.Paths
	var b strings.Builder
	b.WriteString("# Policy for this run (enforced by firehose, not by you)\n\n")
	fmt.Fprintf(&b, "- Tiers, lowest to highest: %s\n", strings.Join(it.policy.Tiers, ", "))
	fmt.Fprintf(&b, "- This merge request's tier: %s\n", it.st.Tier)
	fmt.Fprintf(&b, "- Highest tier firehose may approve: %s\n", orDefault(approveCeil, "none"))
	fmt.Fprintf(&b, "- Highest tier firehose may merge: %s\n", orDefault(mergeCeil, "none"))
	fmt.Fprintf(&b, "- Steward fix rounds: %d used of %d\n", used, it.policy.MaxEditRounds())
	fmt.Fprintf(&b, "- Steward may edit: %s\n", orDefault(strings.Join(sp.Allow, ", "), "any path not denied"))
	fmt.Fprintf(&b, "- Steward may never edit: %s\n", strings.Join(append(append([]string{}, sp.Deny...), it.policy.ProtectedGlobs()...), ", "))
	fmt.Fprintf(&b, "- Approval requires green CI: %v\n", it.policy.RequireCIGreen())
	if o := it.over.list(); len(o) > 0 {
		fmt.Fprintf(&b, "- Switched off by people for this merge request: %s\n", strings.Join(o, ", "))
	}
	return b.String()
}

// waitCI blocks until the pipeline for the head SHA reaches a final state.
func (it *iteration) waitCI() (forge.CIStatus, error) {
	ctx, ev := it.ctx, it.Events
	head := it.cr.HeadSHA
	grace := it.NoneGrace
	if grace == 0 {
		grace = 30 * time.Second
	}
	deadline := time.Now().Add(time.Duration(it.policy.CITimeout))
	announced := false
	for {
		ci, err := it.Forge.CIStatus(ctx, it.ref, head)
		if err != nil {
			return ci, err
		}
		switch ci.State {
		case forge.CIGreen:
			ev.Infof("ci", "%s passed", ciName(ci))
			return ci, nil
		case forge.CIRed:
			var names []string
			for _, j := range ci.FailedJobs {
				names = append(names, j.Name)
			}
			ev.Infof("ci", "%s failed%s", ciName(ci), orDefault(prefixIf(": ", strings.Join(names, ", ")), ""))
			return ci, nil
		case forge.CINone:
			// A pipeline can take a moment to appear after a push.
			if time.Since(it.started) >= grace {
				ev.Infof("ci", "no pipeline for %s", short(head))
				return ci, nil
			}
		case forge.CIRunning:
			if !announced {
				ev.Infof("ci", "%s running, waiting", ciName(ci))
				announced = true
			}
		}
		if time.Now().After(deadline) {
			return ci, fmt.Errorf("CI did not finish within %s", time.Duration(it.policy.CITimeout))
		}
		select {
		case <-ctx.Done():
			return ci, ctx.Err()
		case <-time.After(it.PollInterval):
		}
		live, err := it.Forge.GetChange(ctx, it.ref)
		if err != nil {
			return ci, err
		}
		if live.HeadSHA != head {
			it.newHead = live.HeadSHA
			return ci, errSuperseded
		}
	}
}

// postFindings posts the most severe findings as diff threads. A finding that
// already has a thread (after a crashed run) is not posted twice.
func (it *iteration) postFindings(comments []forge.Comment) error {
	posted := map[string]bool{}
	for _, c := range comments {
		if c.Author == it.self {
			if i := strings.Index(c.Body, findingPrefix); i >= 0 {
				key := c.Body[i:]
				if end := strings.IndexByte(key, ' '); end > 0 {
					posted[key[:end]] = true
				}
			}
		}
	}
	fs := sortedFindings(it.st.Review.Findings)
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
		key := findingPrefix + short(it.st.SHA) + ":" + hex.EncodeToString(sum[:6])
		if posted[key] {
			continue
		}
		body := fmt.Sprintf("**%s: %s**\n\n%s\n\n<!-- %s -->", f.Severity, oneLine(f.Title), strings.TrimSpace(f.Body), key)
		if err := it.Forge.PostFinding(it.ctx, it.ref, it.st.SHA, f, body); err != nil {
			return fmt.Errorf("posting finding on %s:%d: %w", f.File, f.Line, err)
		}
	}
	return nil
}

// agent runs one role and decodes its result into dst. A failed or invalid
// agent result is not an error of the run: it is returned as an escalation
// reason, because a failed step must end with a human and never an approval.
func (it *iteration) agent(role runner.Role, step string, schema json.RawMessage, dst any) (escalation string, err error) {
	ctx, ev := it.ctx, it.Events
	spec := it.policy.Agent(string(role), it.st.Tier)
	rn, ok := it.Runners[spec.Runner]
	if !ok {
		return "", fmt.Errorf("agents.%s: unknown runner %q", role, spec.Runner)
	}
	spent := it.prior + it.st.CostUSD
	if max := it.policy.Budget.PerMRUSD; max > 0 && spent >= max {
		return fmt.Sprintf("budget for this merge request is used up ($%.2f of $%.2f)", spent, max), nil
	}
	prompt := roles.Prompt(role)
	if spec.Prompt != "" {
		var b []byte
		var err error
		if it.LocalPolicy != nil {
			b, err = os.ReadFile(filepath.Join(filepath.Dir(it.LocalPolicyPath), spec.Prompt))
		} else {
			b, err = it.repo.ReadFile(ctx, "refs/heads/"+it.cr.TargetBranch, spec.Prompt)
		}
		if err != nil {
			return "", fmt.Errorf("agents.%s.prompt %s: %w", role, spec.Prompt, err)
		}
		prompt = string(b)
	}
	if err := it.syncContext(); err != nil {
		return "", err
	}
	prompt += it.runContext()

	t := runner.Task{
		Role: role, Prompt: prompt, Dir: it.run.Root, Access: runner.ReadOnly, Schema: schema,
		Model: spec.Model, Effort: spec.Effort, Budget: it.policy.Budget.PerCallUSD,
		Timeout: it.AgentTimeout,
	}
	logDir := it.LogDir
	if logDir == "" {
		logDir = filepath.Join(it.run.Root, "logs")
	}
	it.agentRuns++
	t.LogPath = filepath.Join(logDir, fmt.Sprintf("%02d-%s.jsonl", it.agentRuns, role))
	if role == runner.RoleSteward {
		t.Access = runner.SandboxedFull
		t.Sandbox = runner.SandboxPolicy{
			WritePaths: []string{it.run.Worktree},
			DenyRead:   it.DenyRead,
			NetworkAllow: slices.DeleteFunc(slices.Clone(it.Operator.Sandbox.NetworkAllow), func(h string) bool {
				return strings.EqualFold(h, it.ForgeHost) || strings.EqualFold(h, "api."+it.ForgeHost)
			}),
		}
	}
	if role != runner.RoleSteward {
		ev.Infof(step, "%s started (%s%s)", role, rn.Name(), prefixIf(", ", spec.Model))
	}

	act := make(chan runner.Activity, 64)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for a := range act {
			if a.Kind == "tool" {
				ev.Infof(step, "%s", a.Text)
			} else {
				ev.Verbosef(step, "%s", a.Text)
			}
		}
	}()
	res, runErr := rn.Run(ctx, t, act)
	close(act)
	<-done
	it.st.CostUSD += res.Usage.CostUSD
	if runErr != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		ev.Infof(step, "%s failed: %v", role, runErr)
		return fmt.Sprintf("the %s agent failed: %v", role, runErr), nil
	}
	// The harness validates the result itself, whatever the runner claims.
	if verr := validate(schema, res.Output); verr != nil {
		ev.Infof(step, "%s returned an invalid result: %v", role, verr)
		return fmt.Sprintf("the %s agent returned an invalid result: %v", role, verr), nil
	}
	if err := json.Unmarshal(res.Output, dst); err != nil {
		return fmt.Sprintf("the %s agent returned an unreadable result: %v", role, err), nil
	}
	return "", nil
}

func (it *iteration) runContext() string {
	var b strings.Builder
	b.WriteString("\n\n## Run context\n\n")
	fmt.Fprintf(&b, "- Merge request: %s!%d %q\n", it.ref.Project, it.ref.IID, it.cr.Title)
	fmt.Fprintf(&b, "- Head SHA: %s\n", it.cr.HeadSHA)
	if it.st.Tier != "" {
		fmt.Fprintf(&b, "- Risk tier: %s (tiers, lowest to highest: %s)\n", it.st.Tier, strings.Join(it.policy.Tiers, ", "))
	}
	if it.round > 0 {
		fmt.Fprintf(&b, "- Review round: %d\n", it.round)
	}
	var names []string
	for name := range it.files {
		names = append(names, "context/"+name)
	}
	slices.Sort(names)
	fmt.Fprintf(&b, "- Context files present: %s\n", strings.Join(names, ", "))
	b.WriteString("- The checkout of the head commit is in repo/\n")
	return b.String()
}

func filesNote(changed []string) string {
	if len(changed) == 0 {
		return ""
	}
	return fmt.Sprintf(", %d files changed", len(changed))
}

func reasonsNote(r []string) string {
	if len(r) == 0 {
		return ""
	}
	return ": " + oneLine(strings.Join(r, "; "))
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

func prefixIf(prefix, s string) string {
	if s == "" {
		return ""
	}
	return prefix + s
}

// ciName is how a CI result is called in the log: GitLab has one pipeline
// with a number, GitHub a set of checks.
func ciName(ci forge.CIStatus) string {
	if ci.PipelineID == "" {
		return "checks"
	}
	return "pipeline " + ci.PipelineID
}
