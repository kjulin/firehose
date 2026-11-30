package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/kjulin/firehose/internal/config"
	"github.com/kjulin/firehose/internal/events"
	"github.com/kjulin/firehose/internal/forge"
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

// iteration holds what the stages share that is not a result: the things to
// work with. What a stage concluded is in the work directory, never here.
type iteration struct {
	Deps
	ctx     context.Context
	ref     forge.ChangeRef
	observe bool // nothing is pushed, approved or merged
	started time.Time

	head   string // the commit this iteration is for
	self   string // the account firehose acts as
	policy *config.RepoPolicy
	remote forge.GitRemote
	repo   *workspace.Repo
	run    *workspace.Run
	work   *workdir // nil until prepare: before that the iteration leaves no record

	agentRuns int  // agent calls so far, for transcript names
	statusSet bool // a commit status was written, so the run must leave a final one

	saidNotEnabled bool // a dry run said once that a real run would skip this
}

// end is how an iteration ends. A stage returns one to stop the pipeline;
// close records it. Exactly one of result and err is set.
type end struct {
	result Result
	reason string // one line
	detail string // the whole text, when there is more than the line; for a person
	newSHA string // Pushed: the commit that was pushed

	err     error  // the iteration failed
	movedTo string // superseded: where the head went, if known
}

func (it *iteration) fail(err error) *end { return &end{err: err} }

// skip ends an iteration that does not apply to the merge request.
func (it *iteration) skip(reason string) *end { return &end{result: Skipped, reason: reason} }

// needsPerson ends an iteration that a person has to take over. reason may be
// an agent's multi-paragraph text; its first line becomes the reason line.
func (it *iteration) needsPerson(reason string) *end {
	return &end{result: Escalated, reason: headline(reason), detail: reason}
}

// errSuperseded marks an iteration whose commit is no longer the head. That
// is a normal event, not a failure: close turns it into the Superseded result.
var errSuperseded = errors.New("superseded: the merge request head changed")

func (it *iteration) superseded(movedTo string, cause error) *end {
	err := errSuperseded
	if cause != nil {
		err = fmt.Errorf("%w: %v", errSuperseded, cause)
	}
	return &end{err: err, movedTo: movedTo}
}

// status shows where the iteration stands in the checks of the head commit.
// It is a convenience for people: a failure to write it never stops the run.
func (it *iteration) status(state forge.StatusState, text string) {
	it.writeStatus(it.ctx, state, text)
}

func (it *iteration) writeStatus(ctx context.Context, state forge.StatusState, text string) {
	if it.work == nil {
		return
	}
	var mr mrRec
	if err := it.work.must(fileMR, &mr); err != nil {
		return
	}
	err := it.Forge.SetStatus(ctx, it.ref, it.head, forge.CommitStatus{State: state, Description: text, URL: mr.URL})
	if err != nil {
		it.Events.Verbosef("firehose", "could not set the commit status: %v", err)
		return
	}
	it.statusSet = true
}

// agent runs one role and decodes its result into dst. A failed or invalid
// agent result is not an error of the run: it is returned as an escalation
// reason, because a failed step must end with a human and never an approval.
func (it *iteration) agent(role runner.Role, step string, schema json.RawMessage, dst any) (escalation string, err error) {
	ctx, ev := it.ctx, it.Events
	var mr mrRec
	if err := it.work.must(fileMR, &mr); err != nil {
		return "", err
	}
	var cl classifyRec // not there yet when the classifier itself is asked
	if _, err := it.work.get(fileClassify, &cl); err != nil {
		return "", err
	}
	spec := it.policy.Agent(string(role), cl.Tier)
	rn, ok := it.Runners[spec.Runner]
	if !ok {
		return "", fmt.Errorf("agents.%s: unknown runner %q", role, spec.Runner)
	}
	var spend spendRec // what the agents of this run have cost so far
	if _, err := it.work.get(fileSpend, &spend); err != nil {
		return "", err
	}
	if max := it.policy.Budget.PerRunUSD; max > 0 && spend.USD >= max {
		return fmt.Sprintf("budget for this run is used up ($%.2f of $%.2f)", spend.USD, max), nil
	}
	prompt := roles.Prompt(role)
	if spec.Prompt != "" {
		var b []byte
		var err error
		if it.LocalPolicy != nil {
			b, err = os.ReadFile(filepath.Join(filepath.Dir(it.LocalPolicyPath), spec.Prompt))
		} else {
			b, err = it.repo.ReadFile(ctx, "refs/heads/"+mr.TargetBranch, spec.Prompt)
		}
		if err != nil {
			return "", fmt.Errorf("agents.%s.prompt %s: %w", role, spec.Prompt, err)
		}
		prompt = string(b)
		// The agents' inputs moved from context/ to work/. A prompt written for
		// the old layout would send the agent to files that are not there.
		if strings.Contains(prompt, "context/") {
			return "", fmt.Errorf("agents.%s.prompt %s refers to context/, which was renamed to work/; update the prompt to read the files in work/", role, spec.Prompt)
		}
	}
	// The agent reads the work directory as it is; it has to be what firehose
	// wrote, whatever an earlier agent tried.
	if err := it.work.verify(); err != nil {
		return "", err
	}
	prompt += it.runContext(mr, cl)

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
			// The checkout. The sandbox also lets it write the run directory,
			// work/ included; the checksums in work.go catch any change there.
			WritePaths: []string{it.run.Worktree},
			DenyRead:   it.DenyRead,
			NetworkAllow: slices.DeleteFunc(slices.Clone(it.Operator.Sandbox.NetworkAllow), func(h string) bool {
				return strings.EqualFold(h, it.ForgeHost) || strings.EqualFold(h, "api."+it.ForgeHost)
			}),
		}
	}
	if role == runner.RoleReviewer {
		// A shell, to look at the history of the branch and to check what it
		// wants to check. What it may run is not restricted: the sandbox is
		// the boundary, with no network and nothing to write to but the run
		// directory. The operator hides the directory of all mirrors; of
		// those, git needs the one of this repository.
		t.Access = runner.SandboxedRead
		t.Sandbox = runner.SandboxPolicy{DenyRead: it.DenyRead, AllowRead: []string{it.repo.GitDir}}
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
	if t.Access == runner.SandboxedRead && errors.Is(runErr, runner.ErrSandbox) {
		// Without a sandbox there is no shell, but a review is still worth
		// having: the reviewer works from the files, as it did before.
		ev.Infof(step, "no sandbox on this machine (%v): the reviewer runs without a shell", runErr)
		t.Access, t.Sandbox = runner.ReadOnly, runner.SandboxPolicy{}
		res, runErr = rn.Run(ctx, t, act)
	}
	close(act)
	<-done
	spend.USD += res.Usage.CostUSD
	if err := it.work.put(fileSpend, spend); err != nil {
		return "", err
	}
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

// runContext is the part of an agent's instructions that is about this run.
func (it *iteration) runContext(mr mrRec, cl classifyRec) string {
	var b strings.Builder
	b.WriteString("\n\n## Run context\n\n")
	fmt.Fprintf(&b, "- Merge request: %s!%d %q\n", it.ref.Project, it.ref.IID, mr.Title)
	fmt.Fprintf(&b, "- Head SHA: %s\n", mr.HeadSHA)
	if cl.Tier != "" {
		fmt.Fprintf(&b, "- Risk tier: %s (tiers, lowest to highest: %s)\n", cl.Tier, strings.Join(it.policy.Tiers, ", "))
	}
	var pol policyRec
	if ok, _ := it.work.get(filePolicy, &pol); ok {
		fmt.Fprintf(&b, "- Review round: %d\n", pol.FixRoundsUsed+1)
	}
	var names []string
	for _, name := range it.work.names() {
		names = append(names, "work/"+name)
	}
	fmt.Fprintf(&b, "- Files present: %s\n", strings.Join(names, ", "))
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
