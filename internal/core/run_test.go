package core

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kjulin/firehose/internal/config"
	"github.com/kjulin/firehose/internal/events"
	"github.com/kjulin/firehose/internal/forge"
	fakeforge "github.com/kjulin/firehose/internal/forge/fake"
	"github.com/kjulin/firehose/internal/runner"
	fakerunner "github.com/kjulin/firehose/internal/runner/fake"
	"github.com/kjulin/firehose/internal/secrets"
	"github.com/kjulin/firehose/internal/workspace"
)

const testPolicy = `
enabled_when: '!labels.exists(l, l == "firehose:off")'
tiers: [low, medium, high, critical]
classifier:
  rules:
    - {id: big, tier: high, when: 'diff.lines_changed > 100', reason: big}
    - {id: default, tier: low, when: 'true'}
agents:
  steward:
    max_edit_rounds: 2
    paths: {deny: ['secret/**']}
  approver:
    max_approve_tier: medium
    max_merge_tier: low
escalation: {mention: [author]}
`

const project = "group/proj"

// env is one test scenario: a real bare git remote, a fake forge and a
// scripted runner.
type env struct {
	t      *testing.T
	remote string // bare repo
	seed   string // working clone used to create commits
	forge  *fakeforge.Forge
	runner *fakerunner.Runner
	deps   Deps
	log    *events.Memory
	head   string
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "protocol.file.allow=always", "-c", "init.defaultBranch=main"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// newEnv builds main (with the policy) and a feature branch whose change is
// produced by edit.
func newEnv(t *testing.T, edit func(dir string)) *env {
	t.Helper()
	tmp := t.TempDir()
	e := &env{t: t, remote: filepath.Join(tmp, "remote.git"), seed: filepath.Join(tmp, "seed"), log: &events.Memory{}}
	git(t, tmp, "init", "--bare", "-b", "main", e.remote)
	git(t, tmp, "init", "-b", "main", e.seed)
	write(t, filepath.Join(e.seed, ".firehose.yml"), testPolicy)
	write(t, filepath.Join(e.seed, "src/a.txt"), "one\n")
	git(t, e.seed, "add", "-A")
	git(t, e.seed, "commit", "-m", "base")
	git(t, e.seed, "checkout", "-b", "feature")
	if edit == nil {
		edit = func(dir string) { write(t, filepath.Join(dir, "src/a.txt"), "one\ntwo\n") }
	}
	edit(e.seed)
	git(t, e.seed, "add", "-A")
	git(t, e.seed, "commit", "-m", "change")
	e.head = git(t, e.seed, "rev-parse", "HEAD")
	git(t, e.seed, "push", e.remote, "main", "feature")

	e.forge = fakeforge.New(forge.ChangeRequest{
		Ref: forge.ChangeRef{Project: project, IID: 7}, URL: "https://forge.test/group/proj/-/merge_requests/7",
		Title: "Change", Author: "alice", SourceBranch: "feature", TargetBranch: "main",
		SourceProject: project, HeadSHA: e.head, State: forge.StateOpen,
	})
	e.forge.Remote = forge.GitRemote{URL: e.remote}
	e.forge.CI[e.head] = []forge.CIStatus{{State: forge.CIGreen, PipelineID: "1"}}

	e.runner = &fakerunner.Runner{Script: map[runner.Role][]fakerunner.Response{
		runner.RoleReviewer: {{Output: map[string]any{"resolved": []string{}, "summary": "fine", "findings": []any{}}}},
		runner.RoleSteward:  {{Output: map[string]any{"move": "escalate", "summary": "cannot fix it", "commit_message": ""}}},
		runner.RoleApprover: {{Output: map[string]any{"verdict": "approve", "reasons": []string{"correct and matches intent"}, "fixable": false}}},
	}}
	live := false
	op, err := config.LoadOperator("", false)
	if err != nil {
		t.Fatal(err)
	}
	op.Observe = &live
	op.StateDir = filepath.Join(tmp, "state")
	e.deps = Deps{
		Forge: e.forge, Runners: map[string]runner.Runner{"claude-code": e.runner},
		Workspace: &workspace.Manager{StateDir: op.StateDir}, Operator: op,
		Events: events.New(e.log, events.Verbose), Scrubber: secrets.NewScrubber("glpat-SUPERSECRETTOKEN"),
		CommitName: "firehose", CommitEmail: "bot@forge.test", ForgeHost: "forge.test",
		PollInterval: time.Millisecond, NoneGrace: time.Nanosecond,
	}
	return e
}

func (e *env) run() (Outcome, error) {
	e.t.Helper()
	return Run(context.Background(), e.deps, e.forge.Change.Ref)
}

func (e *env) mustRun(want Result) Outcome {
	e.t.Helper()
	out, err := e.run()
	if err != nil {
		e.t.Fatalf("run: %v\n%s", err, strings.Join(e.log.Lines(), "\n"))
	}
	if out.Result != want {
		e.t.Fatalf("result = %s (%s), want %s\n%s", out.Result, out.Reason, want, strings.Join(e.log.Lines(), "\n"))
	}
	return out
}

func (e *env) calls(role runner.Role) int {
	n := 0
	for _, c := range e.runner.Calls {
		if c.Role == role {
			n++
		}
	}
	return n
}

// steward scripts the steward. It only runs for a commit that is not ready,
// so the approver rejects with something fixable once for each response, and
// approves after that.
func (e *env) steward(rs ...fakerunner.Response) {
	e.runner.Script[runner.RoleSteward] = rs
	var as []fakerunner.Response
	for range rs {
		as = append(as, rejection)
	}
	e.runner.Script[runner.RoleApprover] = append(as, approval)
}

var approval = fakerunner.Response{Output: map[string]any{"verdict": "approve", "reasons": []string{"correct and matches intent"}, "fixable": false}}

var rejection = fakerunner.Response{Output: map[string]any{"verdict": "reject", "reasons": []string{"src/a.txt:2 is wrong"}, "fixable": true}}

func fixResponse(t *testing.T, rel, body string) fakerunner.Response {
	return fakerunner.Response{
		Output: map[string]any{"move": "fix", "summary": "fixed it", "commit_message": "Fix thing"},
		Do: func(task runner.Task) error {
			write(t, filepath.Join(task.Dir, "repo", rel), body)
			return nil
		},
	}
}

func TestApproveAndMergeLowTier(t *testing.T) {
	e := newEnv(t, nil)
	out := e.mustRun(Merged)
	if len(e.forge.Approved) != 1 || e.forge.Approved[0] != e.head || len(e.forge.Merged) != 1 {
		t.Fatalf("approved %v merged %v", e.forge.Approved, e.forge.Merged)
	}
	if out.ExitCode() != 0 || out.Observe {
		t.Fatalf("outcome %+v", out)
	}
	// Steward is sandboxed, the others are read-only.
	for _, c := range e.runner.Calls {
		wantFull := c.Role == runner.RoleSteward
		if (c.Access == runner.SandboxedFull) != wantFull {
			t.Errorf("%s access = %v", c.Role, c.Access)
		}
	}
	// Merged: a second run has nothing to do.
	before := len(e.runner.Calls)
	e.mustRun(Skipped)
	if len(e.runner.Calls) != before {
		t.Fatal("agents ran again after the merge")
	}
}

func TestApproveOnlyAboveMergeCeiling(t *testing.T) {
	e := newEnv(t, nil)
	e.forge.Change.Labels = []string{"firehose:no-merge"}
	e.mustRun(Approved)
	if len(e.forge.Approved) != 1 || len(e.forge.Merged) != 0 {
		t.Fatalf("approved %v merged %v", e.forge.Approved, e.forge.Merged)
	}
	// Run never asks what it did before: a second run on the same commit is
	// a full run.
	e.mustRun(Approved)
	if e.calls(runner.RoleReviewer) != 2 || e.calls(runner.RoleApprover) != 2 {
		t.Fatalf("reviewer ran %d times, approver %d", e.calls(runner.RoleReviewer), e.calls(runner.RoleApprover))
	}
}

// A later review is told which round it is and gets the diff since the commit
// that was reviewed last; the first review gets neither.
func TestLaterReviewRoundGetsTheDiffSinceTheLastReview(t *testing.T) {
	e := newEnv(t, nil)
	var prompts, since []string
	look := fakerunner.Response{
		Output: map[string]any{"resolved": []string{}, "summary": "fine", "findings": []any{}},
		Do: func(task runner.Task) error {
			prompts = append(prompts, task.Prompt)
			b, err := os.ReadFile(filepath.Join(task.Dir, "work", "since-last-review.patch"))
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			since = append(since, string(b))
			return nil
		},
	}
	e.runner.Script[runner.RoleReviewer] = []fakerunner.Response{look, look}
	e.steward(fixResponse(t, "src/a.txt", "one\ntwo\nthree\n"))

	out := e.mustRun(Pushed)
	e.forge.SetHead(out.NewSHA)
	e.forge.CI[out.NewSHA] = []forge.CIStatus{{State: forge.CIGreen, PipelineID: "2"}}
	e.mustRun(Merged)

	if len(prompts) != 2 {
		t.Fatalf("reviewer ran %d times", len(prompts))
	}
	if !strings.Contains(prompts[0], "- Review round: 1\n") || since[0] != "" {
		t.Errorf("first review: since-last-review = %q, prompt tail:\n%s", since[0], prompts[0][len(prompts[0])-400:])
	}
	if !strings.Contains(prompts[1], "- Review round: 2\n") || !strings.Contains(prompts[1], "work/since-last-review.patch") {
		t.Errorf("second review: prompt tail:\n%s", prompts[1][len(prompts[1])-400:])
	}
	// Only the steward's change, not the whole merge request.
	if !strings.Contains(since[1], "+three") || strings.Contains(since[1], "+two") {
		t.Errorf("since-last-review.patch = %q", since[1])
	}
}

// lookingReviewer scripts n reviews without findings and records, for each,
// the prompt and the content of since-last-review.patch ("" when absent).
func lookingReviewer(e *env, n int) (prompts, since *[]string) {
	prompts, since = new([]string), new([]string)
	look := fakerunner.Response{
		Output: map[string]any{"resolved": []string{}, "summary": "fine", "findings": []any{}},
		Do: func(task runner.Task) error {
			b, err := os.ReadFile(filepath.Join(task.Dir, "work", "since-last-review.patch"))
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			*prompts = append(*prompts, task.Prompt)
			*since = append(*since, string(b))
			return nil
		},
	}
	var script []fakerunner.Response
	for range n {
		script = append(script, look)
	}
	e.runner.Script[runner.RoleReviewer] = script
	return prompts, since
}

// The review round counts the steward's fixes, which are in the history of
// the branch. A push by a person, with no fix before it, gets a first review
// of the whole diff.
func TestReviewAfterAPushByAPersonIsAFirstReview(t *testing.T) {
	e := newEnv(t, nil)
	prompts, since := lookingReviewer(e, 2)
	e.steward(fakerunner.Response{Output: map[string]any{"move": "escalate", "summary": "a human decides", "commit_message": ""}})
	e.mustRun(Escalated)

	write(t, filepath.Join(e.seed, "src/a.txt"), "one\nrewritten\n")
	git(t, e.seed, "add", "-A")
	git(t, e.seed, "commit", "-m", "rewritten")
	pushed := git(t, e.seed, "rev-parse", "HEAD")
	git(t, e.seed, "push", e.remote, "feature")
	e.forge.SetHead(pushed)
	e.forge.CI[pushed] = []forge.CIStatus{{State: forge.CIGreen, PipelineID: "2"}}
	e.mustRun(Merged)

	if len(*prompts) != 2 {
		t.Fatalf("reviewer ran %d times", len(*prompts))
	}
	p := (*prompts)[1]
	if !strings.Contains(p, "- Review round: 1\n") || (*since)[1] != "" {
		t.Errorf("since-last-review.patch = %q; prompt tail:\n%s", (*since)[1], p[len(p)-400:])
	}
}

// With several reviewed ancestors the diff starts at the closest one.
func TestReviewRoundDiffStartsAtTheClosestReviewedCommit(t *testing.T) {
	e := newEnv(t, nil)
	prompts, since := lookingReviewer(e, 3)
	e.steward(fixResponse(t, "src/a.txt", "one\ntwo\nthree\n"), fixResponse(t, "src/a.txt", "one\ntwo\nthree\nfour\n"))

	for i := range 2 {
		out := e.mustRun(Pushed)
		e.forge.SetHead(out.NewSHA)
		e.forge.CI[out.NewSHA] = []forge.CIStatus{{State: forge.CIGreen, PipelineID: fmt.Sprint(i + 2)}}
	}
	e.mustRun(Merged)

	if len(*prompts) != 3 {
		t.Fatalf("reviewer ran %d times", len(*prompts))
	}
	if p := (*prompts)[2]; !strings.Contains(p, "- Review round: 3\n") {
		t.Errorf("third review is not round 3; prompt tail:\n%s", p[len(p)-400:])
	}
	// Only the second fix, not everything since the first review.
	if s := (*since)[2]; !strings.Contains(s, "+four") || strings.Contains(s, "+three") {
		t.Errorf("since-last-review.patch = %q", s)
	}
}

// After the target branch is merged into the source branch the base of the
// merge request has moved: the diff since the last review would hold the
// target branch's changes, so the file is left out and the round still counts.
func TestReviewRoundAfterMergeOfTargetHasNoDiffSinceTheLastReview(t *testing.T) {
	e := newEnv(t, nil)
	prompts, since := lookingReviewer(e, 2)
	e.steward(fixResponse(t, "src/a.txt", "one\ntwo\nthree\n"))
	e.mustRun(Pushed)
	git(t, e.seed, "fetch", e.remote, "feature")
	git(t, e.seed, "reset", "--hard", "FETCH_HEAD")

	git(t, e.seed, "checkout", "main")
	write(t, filepath.Join(e.seed, "src/b.txt"), "from main\n")
	git(t, e.seed, "add", "-A")
	git(t, e.seed, "commit", "-m", "on main")
	git(t, e.seed, "checkout", "feature")
	git(t, e.seed, "merge", "--no-ff", "-m", "merge main", "main")
	merged := git(t, e.seed, "rev-parse", "HEAD")
	git(t, e.seed, "push", e.remote, "main", "feature")
	e.forge.SetHead(merged)
	e.forge.CI[merged] = []forge.CIStatus{{State: forge.CIGreen, PipelineID: "2"}}
	e.mustRun(Merged)

	if len(*prompts) != 2 {
		t.Fatalf("reviewer ran %d times", len(*prompts))
	}
	p := (*prompts)[1]
	if !strings.Contains(p, "- Review round: 2\n") {
		t.Errorf("second review is not round 2; prompt tail:\n%s", p[len(p)-400:])
	}
	if (*since)[1] != "" || strings.Contains(p[strings.LastIndex(p, "## Run context"):], "since-last-review.patch") {
		t.Errorf("since-last-review.patch = %q; prompt tail:\n%s", (*since)[1], p[len(p)-400:])
	}
}

// A truncated diff since the last review is not handed to the reviewer: the
// lines that were cut off would count as reviewed.
func TestReviewRoundWithTruncatedDiffSinceTheLastReviewHasNone(t *testing.T) {
	e := newEnv(t, nil)
	prompts, since := lookingReviewer(e, 2)
	big := strings.Repeat(strings.Repeat("x", 99)+"\n", workspace.MaxPatchBytes/100+100)
	e.steward(fixResponse(t, "src/a.txt", big))

	out := e.mustRun(Pushed)
	e.forge.SetHead(out.NewSHA)
	e.forge.CI[out.NewSHA] = []forge.CIStatus{{State: forge.CIGreen, PipelineID: "2"}}
	e.mustRun(Escalated) // the big file makes the tier high

	if len(*prompts) != 2 {
		t.Fatalf("reviewer ran %d times", len(*prompts))
	}
	p := (*prompts)[1]
	if !strings.Contains(p, "- Review round: 2\n") {
		t.Errorf("second review is not round 2; prompt tail:\n%s", p[len(p)-400:])
	}
	if (*since)[1] != "" || strings.Contains(p[strings.LastIndex(p, "## Run context"):], "since-last-review.patch") {
		t.Errorf("since-last-review.patch has %d bytes; prompt tail:\n%s", len((*since)[1]), p[len(p)-400:])
	}
}

// A commit whose review saw a truncated diff.patch is no starting point for
// the diff since the last review: that review did not see the whole change.
func TestReviewRoundAfterATruncatedReviewHasNoDiffSinceTheLastReview(t *testing.T) {
	e := newEnv(t, func(dir string) {
		write(t, filepath.Join(dir, "src/a.txt"), strings.Repeat(strings.Repeat("x", 99)+"\n", workspace.MaxPatchBytes/100+100))
		write(t, filepath.Join(dir, "src/b.txt"), "unseen\n")
	})
	prompts, since := lookingReviewer(e, 2)
	e.steward(fixResponse(t, "src/b.txt", "unseen\nmore\n"))

	out := e.mustRun(Pushed)
	e.forge.SetHead(out.NewSHA)
	e.forge.CI[out.NewSHA] = []forge.CIStatus{{State: forge.CIGreen, PipelineID: "2"}}
	e.mustRun(Escalated) // the big file makes the tier high

	if len(*prompts) != 2 {
		t.Fatalf("reviewer ran %d times", len(*prompts))
	}
	p := (*prompts)[1]
	if !strings.Contains(p, "- Review round: 2\n") {
		t.Errorf("second review is not round 2; prompt tail:\n%s", p[len(p)-400:])
	}
	if (*since)[1] != "" || strings.Contains(p[strings.LastIndex(p, "## Run context"):], "since-last-review.patch") {
		t.Errorf("since-last-review.patch = %q; prompt tail:\n%s", (*since)[1], p[len(p)-400:])
	}
}

// The steward works from the approver's rejection, which it finds in the
// work directory.
func TestStewardGetsTheApproversRejection(t *testing.T) {
	e := newEnv(t, nil)
	var got bool
	e.steward(fakerunner.Response{
		Output: map[string]any{"move": "escalate", "summary": "a human decides", "commit_message": ""},
		Do: func(task runner.Task) error {
			b, err := os.ReadFile(filepath.Join(task.Dir, "work", "approver.json"))
			got = err == nil && strings.Contains(string(b), `"verdict": "reject"`) && strings.Contains(string(b), "src/a.txt:2 is wrong") &&
				strings.Contains(task.Prompt, "work/approver.json")
			return nil
		},
	})
	e.mustRun(Escalated)
	if e.calls(runner.RoleApprover) != 1 || e.calls(runner.RoleSteward) != 1 {
		t.Fatalf("approver %d steward %d", e.calls(runner.RoleApprover), e.calls(runner.RoleSteward))
	}
	if !got {
		t.Error("the steward did not get the approver's rejection")
	}
}

func TestObserveModeDoesNothing(t *testing.T) {
	e := newEnv(t, nil)
	e.deps.Operator.Observe = nil // default is observe
	out := e.mustRun(Merged)
	if !out.Observe || len(e.forge.Approved) != 0 || len(e.forge.Merged) != 0 {
		t.Fatalf("observe run acted: %+v approved %v", out, e.forge.Approved)
	}
	// An observed result does not count as done.
	e.deps.Operator.Observe = new(bool)
	e.mustRun(Merged)
	if len(e.forge.Merged) != 1 {
		t.Fatal("live run after observe run did not merge")
	}
}

func TestStewardFixIsCommittedAndPushed(t *testing.T) {
	e := newEnv(t, nil)
	e.steward(fixResponse(t, "src/a.txt", "one\ntwo\nthree\n"))
	out := e.mustRun(Pushed)
	if out.ExitCode() != 10 {
		t.Fatalf("exit code %d", out.ExitCode())
	}
	remoteHead := git(t, e.remote, "rev-parse", "refs/heads/feature")
	if remoteHead != out.NewSHA || remoteHead == e.head {
		t.Fatalf("remote head %s, outcome %s", remoteHead, out.NewSHA)
	}
	msg := git(t, e.remote, "log", "-1", "--format=%B", remoteHead)
	if !strings.Contains(msg, "Fix thing") || !strings.Contains(msg, stewardTrailer+": round 1") {
		t.Fatalf("commit message %q", msg)
	}
	if e.calls(runner.RoleApprover) != 1 || len(e.forge.Approved) != 0 {
		t.Fatal("the approver must run once, before the fix, and approve nothing")
	}
}

func TestStewardFixOutsideAllowedPathsIsRefused(t *testing.T) {
	for name, rel := range map[string]string{"denied": "secret/key.txt", "policy": ".firehose.yml", "ci": ".gitlab-ci.yml"} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, nil)
			e.steward(fixResponse(t, rel, "x\n"))
			out := e.mustRun(Escalated)
			if !strings.Contains(out.Reason, "outside the allowed paths") {
				t.Fatalf("reason %q", out.Reason)
			}
			if got := git(t, e.remote, "rev-parse", "refs/heads/feature"); got != e.head {
				t.Fatal("refused fix was pushed")
			}
		})
	}
}

func TestStewardFixContainingTokenIsRefused(t *testing.T) {
	e := newEnv(t, nil)
	e.steward(fixResponse(t, "src/a.txt", "token = glpat-SUPERSECRETTOKEN\n"))
	e.mustRun(Escalated)
	if got := git(t, e.remote, "rev-parse", "refs/heads/feature"); got != e.head {
		t.Fatal("a diff containing the token was pushed")
	}
}

func TestCommentContainingTokenIsRefused(t *testing.T) {
	e := newEnv(t, nil)
	e.steward(fakerunner.Response{Output: map[string]any{"move": "escalate", "summary": "the token is glpat-SUPERSECRETTOKEN", "commit_message": ""}})
	if _, err := e.run(); err == nil {
		t.Fatal("expected an error")
	}
	for _, c := range e.forge.Comments {
		if strings.Contains(c.Body, "SUPERSECRET") {
			t.Fatal("token was posted")
		}
	}
}

func TestFixRoundsAreCapped(t *testing.T) {
	e := newEnv(t, func(dir string) {
		write(t, filepath.Join(dir, "src/a.txt"), "one\ntwo\n")
		git(t, dir, "add", "-A")
		git(t, dir, "commit", "-m", "r1\n\n"+stewardTrailer+": round 1")
		write(t, filepath.Join(dir, "src/a.txt"), "one\ntwo\n3\n")
		git(t, dir, "add", "-A")
		git(t, dir, "commit", "-m", "r2\n\n"+stewardTrailer+": round 2")
		write(t, filepath.Join(dir, "src/b.txt"), "b\n")
	})
	e.steward(fixResponse(t, "src/a.txt", "again\n"))
	out := e.mustRun(Escalated)
	if !strings.Contains(out.Reason, "rounds exhausted") || e.calls(runner.RoleSteward) != 0 {
		t.Fatalf("reason %q, steward calls %d", out.Reason, e.calls(runner.RoleSteward))
	}
}

func TestProtectedPathForcesTopTierAndBlocksApproval(t *testing.T) {
	e := newEnv(t, func(dir string) { write(t, filepath.Join(dir, ".firehose.yml"), testPolicy+"\n# loosened\n") })
	out := e.mustRun(Escalated)
	if len(e.forge.Approved) != 0 {
		t.Fatal("approved a change to the policy file")
	}
	if !strings.Contains(out.Reason, "needs a human approval") {
		t.Fatalf("reason %q", out.Reason)
	}
	// The policy that applied was the target branch's, not the MR's.
	if st := e.state(); st.Tier != "critical" {
		t.Fatalf("tier %q", st.Tier)
	}
}

func (e *env) state() *State {
	return loadStates(e.forge.Comments, e.forge.SelfName)[e.forge.Change.HeadSHA]
}

func TestAgentPassCanOnlyRaise(t *testing.T) {
	for _, tc := range []struct{ agent, want string }{{"high", "high"}, {"low", "low"}, {"bogus", "low"}} {
		t.Run(tc.agent, func(t *testing.T) {
			e := newEnv(t, nil)
			pol := strings.Replace(testPolicy, "classifier:", "classifier:\n  agent_pass: true", 1)
			write(t, filepath.Join(e.seed, ".firehose.yml"), pol)
			git(t, e.seed, "checkout", "main")
			write(t, filepath.Join(e.seed, ".firehose.yml"), pol)
			git(t, e.seed, "commit", "-am", "agent pass")
			git(t, e.seed, "push", e.remote, "main")
			e.runner.Script[runner.RoleClassifier] = []fakerunner.Response{{Output: map[string]any{"tier": tc.agent, "reasons": []string{"because"}}}}
			out, err := e.run()
			if tc.agent == "bogus" {
				// Not a known tier: the schema rejects it and the run escalates.
				if err != nil || out.Result != Escalated {
					t.Fatalf("out %+v err %v", out, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if st := e.state(); st.Tier != tc.want {
				t.Fatalf("tier %q want %q", st.Tier, tc.want)
			}
			if tc.want == "high" && len(e.forge.Approved) != 0 {
				t.Fatal("approved above the ceiling")
			}
		})
	}
}

func TestFailedCIGoesToTheStewardWithoutTheApprover(t *testing.T) {
	e := newEnv(t, nil)
	e.forge.CI[e.head] = []forge.CIStatus{{State: forge.CIRed, PipelineID: "1", FailedJobs: []forge.FailedJob{{Name: "unit", Log: "boom"}}}}
	out := e.mustRun(Escalated)
	if e.calls(runner.RoleApprover) != 0 || e.calls(runner.RoleSteward) != 1 || !strings.Contains(out.Reason, "steward: cannot fix it") {
		t.Fatalf("approver calls %d, steward calls %d, reason %q", e.calls(runner.RoleApprover), e.calls(runner.RoleSteward), out.Reason)
	}
	if lines := strings.Join(e.log.Lines(), "\n"); !strings.Contains(lines, "gate: not ready: CI failed") {
		t.Fatalf("log:\n%s", lines)
	}
}

func TestWaitsForCIThenRunsSteward(t *testing.T) {
	e := newEnv(t, nil)
	run := forge.CIStatus{State: forge.CIRunning, PipelineID: "1"}
	e.forge.CI[e.head] = []forge.CIStatus{run, run, run, {State: forge.CIGreen, PipelineID: "1"}}
	e.mustRun(Merged)
	lines := strings.Join(e.log.Lines(), "\n")
	if strings.Index(lines, "review:") > strings.Index(lines, "ci: pipeline 1 running") {
		t.Fatalf("review should run before the CI wait:\n%s", lines)
	}
}

const movedHead = "ffffffffffffffffffffffffffffffffffffffff"

// superseded runs one iteration and checks that it ended as a clean
// SUPERSEDED result that names both commits and left nothing behind.
func (e *env) superseded(to string) Outcome {
	e.t.Helper()
	out := e.mustRun(Superseded)
	if out.ExitCode() != 10 || out.Observe || out.SHA != e.head || out.RunDir != "" {
		e.t.Fatalf("outcome = %+v", out)
	}
	if want := "the head moved from " + short(e.head) + " to " + short(to) + "; run again"; out.Reason != want {
		e.t.Fatalf("reason = %q, want %q", out.Reason, want)
	}
	if len(e.forge.Approved)+len(e.forge.Merged) != 0 {
		e.t.Fatal("approved or merged a stale commit")
	}
	return out
}

func TestSupersededWhileWaitingForCI(t *testing.T) {
	e := newEnv(t, nil)
	e.forge.CI[e.head] = []forge.CIStatus{{State: forge.CIRunning, PipelineID: "1"}}
	e.forge.OnCIStatus = func(n int) {
		if n == 2 {
			e.forge.SetHead(movedHead)
		}
	}
	e.superseded(movedHead)
	if e.calls(runner.RoleSteward) != 0 {
		t.Fatal("steward ran on a superseded commit")
	}
}

func TestApproveRefusedWhenHeadMovesAtTheLastMoment(t *testing.T) {
	e := newEnv(t, nil)
	e.runner.Script[runner.RoleApprover] = []fakerunner.Response{{
		Output: map[string]any{"verdict": "approve", "reasons": []string{"correct and matches intent"}, "fixable": false},
		Do:     func(runner.Task) error { e.forge.SetHead(movedHead); return nil },
	}}
	e.superseded(movedHead)
}

// The forge refuses a finding for a commit that is no longer the head. That
// ends the run as superseded, not as an error.
func TestSupersededWhilePostingFindings(t *testing.T) {
	e := newEnv(t, nil)
	e.runner.Script[runner.RoleReviewer] = []fakerunner.Response{{
		Output: map[string]any{"resolved": []string{}, "summary": "one issue", "findings": []any{
			map[string]any{"file": "src/a.txt", "line": 2, "severity": "major", "title": "Wrong", "body": "It is wrong."},
		}},
		Do: func(runner.Task) error { e.forge.SetHead(movedHead); return nil },
	}}
	e.superseded(movedHead)
	if len(e.forge.Findings) != 0 {
		t.Fatalf("findings posted for a stale commit: %+v", e.forge.Findings)
	}
	if e.calls(runner.RoleSteward) != 0 {
		t.Fatal("steward ran on a superseded commit")
	}

	// The commit is the head again. Its threads were never posted, so the
	// review must not count as done.
	e.forge.SetHead(e.head)
	e.runner.Script[runner.RoleReviewer] = []fakerunner.Response{{
		Output: map[string]any{"resolved": []string{}, "summary": "one issue", "findings": []any{
			map[string]any{"file": "src/a.txt", "line": 2, "severity": "major", "title": "Wrong", "body": "It is wrong."},
		}},
	}}
	if _, err := e.run(); err != nil {
		t.Fatal(err)
	}
	if len(e.forge.Findings) != 1 {
		t.Fatalf("findings after the rerun: %+v", e.forge.Findings)
	}
}

// A superseded run records what it knows: the reviewer's cost counts towards
// the budget and the status comment does not stay "In progress".
func TestSupersededRunSavesItsState(t *testing.T) {
	e := newEnv(t, nil)
	e.runner.Script[runner.RoleReviewer] = []fakerunner.Response{{
		Output: map[string]any{"resolved": []string{}, "summary": "fine", "findings": []any{}},
		Usage:  runner.Usage{CostUSD: 0.5},
	}}
	e.forge.CI[e.head] = []forge.CIStatus{{State: forge.CIRunning, PipelineID: "1"}}
	e.forge.OnCIStatus = func(n int) {
		if n == 2 {
			e.forge.SetHead(movedHead)
		}
	}
	e.superseded(movedHead)
	st := loadStates(e.forge.Comments, e.forge.SelfName)[e.head]
	if st == nil || !st.Superseded || st.CostUSD != 0.5 || st.Result != Superseded {
		t.Fatalf("state = %+v", st)
	}
	var status string
	for _, c := range e.forge.Comments {
		if strings.Contains(c.Body, statusKey(e.head)) {
			status = c.Body
		}
	}
	if !strings.Contains(status, "superseded by a newer commit") || strings.Contains(status, "In progress") {
		t.Fatalf("status comment:\n%s", status)
	}
}

// Someone pushes while the steward works on a fix. The push of the fix is
// refused and the branch stays as they left it.
func TestSupersededWhenTheFixCannotBePushed(t *testing.T) {
	e := newEnv(t, nil)
	write(t, filepath.Join(e.seed, "src/b.txt"), "theirs\n")
	git(t, e.seed, "add", "-A")
	git(t, e.seed, "commit", "-m", "theirs")
	theirs := git(t, e.seed, "rev-parse", "HEAD")
	fix := fixResponse(t, "src/a.txt", "one\ntwo\nthree\n")
	edit := fix.Do
	fix.Do = func(task runner.Task) error {
		git(t, e.seed, "push", e.remote, "feature")
		e.forge.SetHead(theirs)
		return edit(task)
	}
	e.steward(fix)
	e.superseded(theirs)
	if got := git(t, e.remote, "rev-parse", "refs/heads/feature"); got != theirs {
		t.Fatalf("remote head %s, want %s", got, theirs)
	}
}

// The forge refuses the approval because the head moved after the last check.
func TestSupersededWhenTheForgeRefusesTheApproval(t *testing.T) {
	e := newEnv(t, nil)
	e.forge.OnApprove = func() { e.forge.SetHead(movedHead) }
	e.superseded(movedHead)
}

// An approval that failed for another reason is an error, not a moved head.
func TestFailedApprovalIsNotSuperseded(t *testing.T) {
	e := newEnv(t, nil)
	e.forge.Err["Approve"] = errors.New("head moved and the stale approval could not be dismissed")
	out, err := e.run()
	if err == nil || out.Result == Superseded || out.RunDir == "" {
		t.Fatalf("outcome = %+v, err = %v", out, err)
	}
}

// The head moves between the approval and the merge. The approval is on the
// merge request, so the run must not end as a clean "run again".
func TestHeadMovingAfterTheApprovalEscalates(t *testing.T) {
	e := newEnv(t, nil)
	e.forge.OnMerge = func() { e.forge.SetHead(movedHead) }
	out := e.mustRun(Escalated)
	if out.ExitCode() != 20 || !strings.Contains(out.Reason, "the approval is still on the merge request") {
		t.Fatalf("outcome = %+v", out)
	}
	if len(e.forge.Approved) != 1 || len(e.forge.Merged) != 0 {
		t.Fatalf("approved %v merged %v", e.forge.Approved, e.forge.Merged)
	}
}

// Right after a push the forge's API may still report the previous head. The
// fetched branch shows it, and no agent runs.
func TestSupersededWhenTheForgeLagsBehindTheBranch(t *testing.T) {
	e := newEnv(t, nil)
	write(t, filepath.Join(e.seed, "src/a.txt"), "one\ntwo\nthree\n")
	git(t, e.seed, "commit", "-am", "newer")
	newer := git(t, e.seed, "rev-parse", "HEAD")
	git(t, e.seed, "push", e.remote, "feature")

	e.superseded(newer)
	if e.calls(runner.RoleReviewer) != 0 {
		t.Fatal("reviewer ran on a stale head")
	}
	if len(e.forge.Comments) != 0 {
		t.Fatalf("commented on a stale head: %+v", e.forge.Comments)
	}

	// Once the forge has caught up, the same command runs normally.
	e.forge.SetHead(newer)
	e.forge.CI[newer] = []forge.CIStatus{{State: forge.CIGreen, PipelineID: "2"}}
	e.mustRun(Merged)
}

// The author amends and force-pushes, and the forge still reports the old
// head. A mirror that never fetched the old head does not have it; that is
// still a stale head, not an error.
func TestSupersededWhenTheForgeLagsBehindAForcePush(t *testing.T) {
	e := newEnv(t, nil)
	write(t, filepath.Join(e.seed, "src/a.txt"), "one\ntwo, amended\n")
	git(t, e.seed, "commit", "-a", "--amend", "-m", "change, amended")
	amended := git(t, e.seed, "rev-parse", "HEAD")
	git(t, e.seed, "push", "--force", e.remote, "feature")

	e.superseded(amended)
	if e.calls(runner.RoleReviewer) != 0 {
		t.Fatal("reviewer ran on a stale head")
	}
	if len(e.forge.Comments) != 0 {
		t.Fatalf("commented on a stale head: %+v", e.forge.Comments)
	}
}

// approverThen makes the approver approve and run do while it "works", which
// stands for a person acting on the merge request during the agent's run.
func (e *env) approverThen(do func()) {
	e.runner.Script[runner.RoleApprover] = []fakerunner.Response{{
		Output: map[string]any{"verdict": "approve", "reasons": []string{"correct and matches intent"}, "fixable": false},
		Do:     func(runner.Task) error { do(); return nil },
	}}
}

// Every documented brake still works when it is set while the agents run.
func TestBrakeSetWhileTheApproverRuns(t *testing.T) {
	tests := []struct {
		name     string
		do       func(e *env)
		want     Result
		approved int
		reason   string
	}{
		{"off label", func(e *env) { e.forge.Change.Labels = []string{"firehose:off"} }, Skipped, 0, "enabled_when is false"},
		{"no-approve label", func(e *env) { e.forge.Change.Labels = []string{"firehose:no-approve"} }, Escalated, 0, "approval was switched off"},
		{"review thread", func(e *env) { e.forge.AddThread("alice", "Please wait.", false) }, Escalated, 0, "1 unresolved review thread(s) from people"},
		{"draft", func(e *env) { e.forge.Change.Draft = true }, Escalated, 0, "merge request is a draft"},
		{"conflict", func(e *env) { e.forge.Change.HasConflicts = true }, Escalated, 0, "merge request has conflicts"},
		{"closed", func(e *env) { e.forge.Change.State = forge.StateClosed }, Skipped, 0, "merge request is closed"},
		{"merged", func(e *env) { e.forge.Change.State = forge.StateMerged }, Skipped, 0, "merge request is merged"},
		{"no-merge label", func(e *env) { e.forge.Change.Labels = []string{"firehose:no-merge"} }, Approved, 1, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, nil)
			e.approverThen(func() { tt.do(e) })
			out := e.mustRun(tt.want)
			if len(e.forge.Approved) != tt.approved {
				t.Errorf("approved %v, want %d", e.forge.Approved, tt.approved)
			}
			if wantMerged := tt.want == Merged; (len(e.forge.Merged) == 1) != wantMerged {
				t.Errorf("merged %v", e.forge.Merged)
			}
			if !strings.Contains(out.Reason, tt.reason) {
				t.Errorf("reason = %q, want it to contain %q", out.Reason, tt.reason)
			}
			// The agents ran, so every outcome is recorded: their cost counts
			// towards the budget and the status comment is not left unfinished.
			st := loadStates(e.forge.Comments, e.forge.SelfName)[e.head]
			if st == nil || st.Result != tt.want || st.Approver == nil {
				t.Errorf("state = %+v, want result %s with the approver recorded", st, tt.want)
			}
			for _, c := range e.forge.Comments {
				if strings.Contains(c.Body, "In progress") {
					t.Errorf("status comment still in progress:\n%s", c.Body)
				}
			}
		})
	}
}

// A refusal that comes with a moved head is a superseded run, not an
// escalation: nobody is asked to look at a commit that is no longer the head.
func TestApprovalRefusedAfterTheHeadMovedIsSuperseded(t *testing.T) {
	e := newEnv(t, nil)
	e.forge.Err["Approve"] = fmt.Errorf("fake: approve rejected: %w", forge.ErrRefused)
	e.forge.OnApprove = func() { e.forge.SetHead(movedHead) }
	e.superseded(movedHead)
	if len(e.forge.Approved)+len(e.forge.Merged) != 0 {
		t.Fatal("approved or merged")
	}
	for _, c := range e.forge.Comments {
		if strings.Contains(c.Body, "needs a human") {
			t.Fatalf("escalated:\n%s", c.Body)
		}
	}
}

// A refusal by the forge is not an error of the run: it is recorded and a
// person is asked, and nothing is retried.
func TestApprovalRefusedByTheForgeEscalates(t *testing.T) {
	e := newEnv(t, nil)
	e.forge.Err["Approve"] = fmt.Errorf("fake: approve rejected (an author cannot approve their own pull request): %w", forge.ErrRefused)
	out := e.mustRun(Escalated)
	if out.ExitCode() != 20 || !strings.Contains(out.Reason, "the forge refused firehose's approval") || !strings.Contains(out.Reason, "own pull request") {
		t.Fatalf("outcome = %+v", out)
	}
	if len(e.forge.Approved)+len(e.forge.Merged) != 0 {
		t.Fatal("approved or merged")
	}
	var status, escalation bool
	for _, c := range e.forge.Comments {
		status = status || (strings.Contains(c.Body, "ESCALATED") && !strings.Contains(c.Body, "In progress"))
		escalation = escalation || strings.Contains(c.Body, "needs a human")
	}
	if !status || !escalation {
		t.Fatalf("status recorded %v, escalation posted %v:\n%+v", status, escalation, e.forge.Comments)
	}
}

// The one-line reason, which is also what the escalation hook gets, is cut
// short. What the forge said has to come before the cut, ahead of the
// client's guess at a cause.
func TestApprovalRefusedKeepsTheForgesReasonInTheResultLine(t *testing.T) {
	e := newEnv(t, nil)
	const said = "422 Unprocessable Entity: Review cannot be requested from pull request author."
	e.forge.Err["Approve"] = forge.Refused("github: approve rejected: "+said+" (GitHub refuses, for example, an author's approval of their own pull request)",
		errors.New("github: POST /repos/group/proj/pulls/7/reviews: "+said))
	out := e.mustRun(Escalated)
	if !strings.Contains(out.Reason, said) || strings.Contains(out.Reason, forge.ErrRefused.Error()) {
		t.Fatalf("reason = %q", out.Reason)
	}
	if st := e.state(); st == nil || !strings.Contains(st.Reason, said) {
		t.Fatalf("state = %+v", st)
	}
}

// Any other failure of the approve call stays an error.
func TestApprovalFailureThatIsNotARefusalIsAnError(t *testing.T) {
	e := newEnv(t, nil)
	e.forge.Err["Approve"] = errors.New("fake: connection reset")
	if _, err := e.run(); err == nil || !strings.Contains(err.Error(), "connection reset") {
		t.Fatalf("err = %v", err)
	}
}

// The comments stay short however much the steward writes: the first line of
// its text is the reason, the rest is folded.
func TestEscalationCommentsAreShort(t *testing.T) {
	e := newEnv(t, nil)
	essay := "A person must decide whether the cache may be shared.\n\n" + strings.Repeat("- A long point about the cache.\n", 40)
	e.steward(fakerunner.Response{Output: map[string]any{"move": "escalate", "summary": essay, "commit_message": ""}})
	out := e.mustRun(Escalated)
	if out.Reason != "steward: A person must decide whether the cache may be shared." {
		t.Fatalf("reason = %q", out.Reason)
	}
	var seen int
	for _, c := range e.forge.Comments {
		if !strings.Contains(c.Body, "A long point about the cache.") {
			continue
		}
		seen++
		// Everything before the first folded section is what people see.
		vis, _, folded := strings.Cut(c.Body, "<details>")
		if !folded || strings.Contains(vis, "A long point") || strings.Count(vis, "\n") > 8 {
			t.Errorf("visible part is not short:\n%s", vis)
		}
		if !strings.Contains(vis, "A person must decide whether the cache may be shared.") {
			t.Errorf("visible part lacks the reason:\n%s", vis)
		}
	}
	if seen != 2 {
		t.Fatalf("the full text is in %d comments, want the status and the escalation comment", seen)
	}
}

// statuses returns what the run wrote as commit status, as "state: text".
func (e *env) statuses() []string {
	var out []string
	for _, s := range e.forge.Statuses {
		if s.Status.URL != e.forge.Change.URL {
			e.t.Errorf("status %q links to %q", s.Status.Description, s.Status.URL)
		}
		out = append(out, short(s.SHA)+" "+string(s.Status.State)+": "+s.Status.Description)
	}
	return out
}

func TestCommitStatusFollowsTheRun(t *testing.T) {
	stages := func(e *env, last ...string) []string {
		h := short(e.head)
		return append([]string{h + " pending: classifying", h + " pending: reviewing", h + " pending: waiting for CI", h + " pending: approver is judging"}, last...)
	}
	t.Run("merged", func(t *testing.T) {
		e := newEnv(t, nil)
		e.mustRun(Merged)
		h := short(e.head)
		if got, want := e.statuses(), stages(e, h+" success: approved and merged"); !slices.Equal(got, want) {
			t.Errorf("statuses:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		// Done for this commit: a second run writes nothing.
		e.mustRun(Skipped)
		if n := len(e.forge.Statuses); n != 5 {
			t.Errorf("%d statuses after the second run", n)
		}
	})
	t.Run("approved, not merged", func(t *testing.T) {
		e := newEnv(t, nil)
		e.forge.Change.Labels = []string{"firehose:no-merge"}
		e.mustRun(Approved)
		if got := e.statuses(); got[len(got)-1] != short(e.head)+" success: approved" {
			t.Errorf("last status: %s", got[len(got)-1])
		}
	})
	t.Run("escalated waits for a person", func(t *testing.T) {
		e := newEnv(t, nil)
		e.steward(fakerunner.Response{Output: map[string]any{"move": "escalate", "summary": "Decide whether to keep the cache.", "commit_message": ""}})
		e.mustRun(Escalated)
		h := short(e.head)
		if got, want := e.statuses(), stages(e, h+" pending: steward is working", h+" pending: waiting for a person: steward: Decide whether to keep the cache."); !slices.Equal(got, want) {
			t.Errorf("statuses:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	})
	t.Run("pushed", func(t *testing.T) {
		e := newEnv(t, nil)
		e.steward(fixResponse(t, "src/a.txt", "one\ntwo\nthree\n"))
		out := e.mustRun(Pushed)
		// The line is on the commit that was worked on; the new one starts clean.
		if got, want := e.statuses(), stages(e, short(e.head)+" pending: steward is working", short(e.head)+" success: fix pushed, continues on "+short(out.NewSHA)); !slices.Equal(got, want) {
			t.Errorf("statuses:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	})
	t.Run("observe mode waits for a person", func(t *testing.T) {
		e := newEnv(t, nil)
		e.deps.Operator.Observe = nil
		e.mustRun(Merged)
		if got := e.statuses(); got[len(got)-1] != short(e.head)+" pending: observe only, would be MERGED; waiting for a person" {
			t.Errorf("last status: %s", got[len(got)-1])
		}
	})
	t.Run("superseded", func(t *testing.T) {
		e := newEnv(t, nil)
		e.approverThen(func() { e.forge.SetHead(movedHead) })
		e.mustRun(Superseded)
		want := short(e.head) + " success: the head moved from " + short(e.head) + " to " + short(movedHead) + "; run again"
		if got := e.statuses(); got[len(got)-1] != want {
			t.Errorf("last status: %s", got[len(got)-1])
		}
	})
	t.Run("switched off while running", func(t *testing.T) {
		e := newEnv(t, nil)
		e.approverThen(func() { e.forge.Change.Labels = []string{"firehose:off"} })
		e.mustRun(Skipped)
		if got := e.statuses(); got[len(got)-1] != short(e.head)+" success: skipped: enabled_when is false for this merge request" {
			t.Errorf("last status: %s", got[len(got)-1])
		}
	})
	t.Run("a failed run does not leave a stage behind", func(t *testing.T) {
		e := newEnv(t, nil)
		e.forge.Err["Approve"] = errors.New("fake: connection reset")
		if _, err := e.run(); err == nil {
			t.Fatal("expected an error")
		}
		if got := e.statuses(); got[len(got)-1] != short(e.head)+" error: the run failed; see firehose's logs" {
			t.Errorf("last status: %s", got[len(got)-1])
		}
	})
	t.Run("a cancelled run still writes the final line", func(t *testing.T) {
		e := newEnv(t, nil)
		ctx, cancel := context.WithCancel(context.Background())
		e.steward(fakerunner.Response{Err: context.Canceled, Do: func(runner.Task) error { cancel(); return nil }})
		if _, err := Run(ctx, e.deps, e.forge.Change.Ref); err == nil {
			t.Fatal("expected an error")
		}
		if got := e.statuses(); !strings.HasSuffix(got[len(got)-1], " error: the run failed; see firehose's logs") {
			t.Errorf("last status: %s", got[len(got)-1])
		}
	})
	t.Run("skipped at once writes nothing", func(t *testing.T) {
		e := newEnv(t, nil)
		e.forge.Change.Labels = []string{"firehose:off"}
		e.mustRun(Skipped)
		if got := e.statuses(); len(got) != 0 {
			t.Errorf("statuses: %v", got)
		}
	})
	t.Run("dry run writes nothing", func(t *testing.T) {
		e := newEnv(t, nil)
		e.deps.DryRun = true
		e.mustRun(Merged)
		if got := e.statuses(); len(got) != 0 {
			t.Errorf("statuses: %v", got)
		}
	})
	t.Run("a forge that refuses the status does not stop the run", func(t *testing.T) {
		e := newEnv(t, nil)
		e.forge.Err["SetStatus"] = errors.New("fake: 403")
		e.mustRun(Merged)
	})
}

func TestNoPipelineBlocksApproval(t *testing.T) {
	e := newEnv(t, nil)
	delete(e.forge.CI, e.head)
	out := e.mustRun(Escalated)
	if !strings.Contains(out.Reason, "CI is none") {
		t.Fatalf("reason %q", out.Reason)
	}
}

func TestUnresolvedHumanThreadBlocksApproval(t *testing.T) {
	e := newEnv(t, nil)
	e.forge.AddThread("bob", "please rename this", false)
	e.mustRun(Escalated)
	// The thread is the steward's to answer; no approver is needed to say
	// that the commit is not ready.
	if e.calls(runner.RoleApprover) != 0 || e.calls(runner.RoleSteward) != 1 {
		t.Fatalf("approver %d steward %d", e.calls(runner.RoleApprover), e.calls(runner.RoleSteward))
	}
}

func TestDraftBlocksApproval(t *testing.T) {
	e := newEnv(t, nil)
	e.forge.Change.Draft = true
	e.mustRun(Escalated)
}

func TestFixableRejectionGoesToTheSteward(t *testing.T) {
	e := newEnv(t, nil)
	e.steward(fakerunner.Response{
		Output: map[string]any{"move": "fix", "summary": "restored", "commit_message": "Restore test"},
		Do: func(task runner.Task) error {
			if _, err := os.Stat(filepath.Join(task.Dir, "work", "approver.json")); err != nil {
				return err
			}
			write(t, filepath.Join(task.Dir, "repo", "src/a.txt"), "restored\n")
			return nil
		},
	})
	e.mustRun(Pushed)
	if e.calls(runner.RoleSteward) != 1 || e.calls(runner.RoleApprover) != 1 {
		t.Fatalf("steward %d approver %d", e.calls(runner.RoleSteward), e.calls(runner.RoleApprover))
	}
}

// The approver and the steward take time. What people switch off while they
// run holds for the push: the merge request is read again immediately before.
func TestBrakeSetWhileTheAgentsRunStopsThePush(t *testing.T) {
	for name, tc := range map[string]struct {
		brake func(e *env)
		want  Result
	}{
		"steward off": {func(e *env) { e.forge.Change.Labels = []string{"firehose:no-steward"} }, Escalated},
		"off":         {func(e *env) { e.forge.Change.Labels = []string{"firehose:off"} }, Skipped},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, nil)
			e.steward(fixResponse(t, "src/a.txt", "one\ntwo\nthree\n"))
			e.runner.Script[runner.RoleApprover] = []fakerunner.Response{{
				Output: rejection.Output,
				Do:     func(runner.Task) error { tc.brake(e); return nil },
			}}
			e.mustRun(tc.want)
			if git(t, e.remote, "rev-parse", "refs/heads/feature") != e.head {
				t.Fatal("a fix was pushed")
			}
		})
	}
}

// The steward has two moves. Anything else, such as the proposal it could
// make before the approver came first, is not a valid answer.
func TestStewardCannotProposeApproval(t *testing.T) {
	e := newEnv(t, nil)
	e.steward(fakerunner.Response{Output: map[string]any{"move": "propose", "summary": "all good", "commit_message": ""}})
	out := e.mustRun(Escalated)
	if !strings.Contains(out.Reason, "invalid result") || len(e.forge.Approved) != 0 {
		t.Fatalf("reason %q, approved %v", out.Reason, e.forge.Approved)
	}
}

// Without a fix round left, or with fixes switched off, no steward is paid
// for: the reason goes straight to a person.
func TestStewardIsNotAskedWhenItCouldNotPush(t *testing.T) {
	e := newEnv(t, nil)
	e.forge.Change.HasConflicts = true
	e.forge.CI[e.head] = []forge.CIStatus{{State: forge.CIRed, PipelineID: "1"}}
	out := e.mustRun(Escalated)
	if e.calls(runner.RoleSteward) != 0 || e.calls(runner.RoleApprover) != 0 {
		t.Fatalf("steward %d approver %d", e.calls(runner.RoleSteward), e.calls(runner.RoleApprover))
	}
	if want := "not ready to merge: CI failed; no fix by the steward: merge request has conflicts"; out.Reason != want {
		t.Fatalf("reason %q, want %q", out.Reason, want)
	}
}

// Where only a person can approve, the approver is still asked: its
// rejection gives the steward work, and its approval is passed on as advice.
func TestApproverIsAdvisoryOnADraft(t *testing.T) {
	e := newEnv(t, nil)
	e.forge.Change.Draft = true
	out := e.mustRun(Escalated)
	if want := "not eligible for approval: merge request is a draft; firehose's approver would approve"; out.Reason != want {
		t.Fatalf("reason %q, want %q", out.Reason, want)
	}
	if e.calls(runner.RoleApprover) != 1 || e.calls(runner.RoleSteward) != 0 || len(e.forge.Approved) != 0 {
		t.Fatalf("approver %d steward %d approved %v", e.calls(runner.RoleApprover), e.calls(runner.RoleSteward), e.forge.Approved)
	}

	e = newEnv(t, nil)
	e.forge.Change.Draft = true
	e.steward(fixResponse(t, "src/a.txt", "one\ntwo\nthree\n"))
	e.mustRun(Pushed)
}

func TestNonFixableRejectionEscalates(t *testing.T) {
	e := newEnv(t, nil)
	e.runner.Script[runner.RoleApprover] = []fakerunner.Response{{Output: map[string]any{"verdict": "reject", "reasons": []string{"product decision"}, "fixable": false}}}
	e.mustRun(Escalated)
	if e.calls(runner.RoleSteward) != 0 {
		t.Fatal("steward ran after a non-fixable rejection")
	}
}

func TestInvalidAgentResultEscalatesAndNeverApproves(t *testing.T) {
	for _, role := range []runner.Role{runner.RoleReviewer, runner.RoleSteward, runner.RoleApprover} {
		t.Run(string(role), func(t *testing.T) {
			e := newEnv(t, nil)
			if role == runner.RoleSteward {
				e.runner.Script[runner.RoleApprover] = []fakerunner.Response{rejection}
			}
			e.runner.Script[role] = []fakerunner.Response{{Output: map[string]any{"verdict": "approve!!", "nonsense": true}}}
			e.mustRun(Escalated)
			if len(e.forge.Approved) != 0 {
				t.Fatal("approved after an invalid result")
			}
		})
	}
}

func TestAgentErrorEscalates(t *testing.T) {
	e := newEnv(t, nil)
	e.runner.Script[runner.RoleApprover] = []fakerunner.Response{{Err: errors.New("model unavailable")}}
	e.mustRun(Escalated)
	if len(e.forge.Approved) != 0 {
		t.Fatal("approved")
	}
}

// Run takes no result over from an earlier run on the same commit. Not
// reporting a finding twice is the reviewer's job: it finds its thread in
// the comments. The comment of the review is replaced, not added to.
func TestASecondRunOnTheSameCommitIsFresh(t *testing.T) {
	e := newEnv(t, nil)
	var sawThread bool
	e.runner.Script[runner.RoleReviewer] = []fakerunner.Response{
		{Output: map[string]any{"resolved": []string{}, "summary": "one issue", "findings": []any{
			map[string]any{"file": "src/a.txt", "line": 2, "severity": "major", "title": "Wrong", "body": "It is wrong."},
		}}},
		{Output: map[string]any{"resolved": []string{}, "summary": "still one issue", "findings": []any{}},
			Do: func(task runner.Task) error {
				b, err := os.ReadFile(filepath.Join(task.Dir, "work", "comments.json"))
				sawThread = strings.Contains(string(b), "major: Wrong") && strings.Contains(string(b), `"by_firehose": true`)
				return err
			}},
	}
	e.steward(fakerunner.Response{Output: map[string]any{"move": "escalate", "summary": "stuck", "commit_message": ""}})
	e.runner.Script[runner.RoleApprover] = []fakerunner.Response{rejection} // in both runs
	e.mustRun(Escalated)
	e.mustRun(Escalated)
	if e.calls(runner.RoleReviewer) != 2 || e.calls(runner.RoleApprover) != 2 || e.calls(runner.RoleSteward) != 2 {
		t.Fatalf("reviewer %d, approver %d, steward %d", e.calls(runner.RoleReviewer), e.calls(runner.RoleApprover), e.calls(runner.RoleSteward))
	}
	if !sawThread || len(e.forge.Findings) != 1 {
		t.Fatalf("second review saw its thread: %v; findings posted %d times", sawThread, len(e.forge.Findings))
	}
	var reviews []string
	for _, c := range e.forge.Comments {
		if strings.Contains(c.Body, reviewKey(e.head)) {
			reviews = append(reviews, c.Body)
		}
	}
	if len(reviews) != 1 || !strings.Contains(reviews[0], "still one issue") || !strings.Contains(reviews[0], "New in this review: no findings") {
		t.Fatalf("review comments: %q", reviews)
	}
}

// A review closes the threads of its own earlier findings that no longer
// hold. It cannot close a thread that a person opened.
func TestReviewResolvesItsOwnEarlierThreads(t *testing.T) {
	e := newEnv(t, nil)
	mine := e.forge.AddThread(e.forge.SelfName, "**major: Wrong**\n\nIt is wrong.", false)
	theirs := e.forge.AddThread("bob", "please rename this", false)
	answered := e.forge.AddThread(e.forge.SelfName, "**minor: Odd**\n\nIt is odd.", false)
	e.forge.AddThread("bob", "keep this open, I will decide", false)
	e.forge.Comments[len(e.forge.Comments)-1].ThreadID = answered.ThreadID
	e.runner.Script[runner.RoleReviewer] = []fakerunner.Response{{Output: map[string]any{
		"summary": "the earlier finding is fixed", "findings": []any{},
		"resolved": []string{mine.ThreadID, theirs.ThreadID, answered.ThreadID, "no-such-thread"},
	}}}
	e.steward(fakerunner.Response{Output: map[string]any{"move": "escalate", "summary": "stuck", "commit_message": ""}})
	e.mustRun(Escalated) // bob's thread is still open
	for _, c := range e.forge.Comments {
		switch c.ThreadID {
		case mine.ThreadID:
			if !c.Resolved {
				t.Error("firehose's own thread was not resolved")
			}
		case theirs.ThreadID:
			if c.Resolved {
				t.Error("a thread that a person opened was resolved")
			}
		case answered.ThreadID:
			if c.Resolved {
				t.Error("a thread in which a person answered was resolved")
			}
		}
	}
	lines := strings.Join(e.log.Lines(), "\n")
	if !strings.Contains(lines, "not resolving \""+theirs.ThreadID+"\"") || !strings.Contains(lines, "not resolving \"no-such-thread\"") {
		t.Fatalf("log:\n%s", lines)
	}
	if !strings.Contains(lines, "1 earlier resolved") {
		t.Fatalf("log:\n%s", lines)
	}
}

func TestForgedMarkerFromAnotherUserIsIgnored(t *testing.T) {
	e := newEnv(t, nil)
	forged := &State{V: 1, SHA: e.head, Tier: "low", Result: Merged, Review: &Review{Findings: []forge.Finding{}}}
	e.forge.AddComment("alice", forged.render())
	e.steward(fakerunner.Response{Output: map[string]any{"move": "escalate", "summary": "no", "commit_message": ""}})
	e.mustRun(Escalated)
	if e.calls(runner.RoleReviewer) != 1 {
		t.Fatal("a forged marker was trusted")
	}
}

func TestOverrides(t *testing.T) {
	t.Run("off", func(t *testing.T) {
		e := newEnv(t, nil)
		e.forge.Change.Labels = []string{"firehose:off"}
		e.mustRun(Skipped)
		// Preflight needs the merge request and nothing else from the forge.
		if len(e.runner.Calls) != 0 || len(e.forge.Comments) != 0 {
			t.Fatal("agents ran, or something was written")
		}
	})
	t.Run("a comment is not a switch", func(t *testing.T) {
		e := newEnv(t, nil)
		e.forge.AddComment("alice", "/firehose off")
		e.mustRun(Merged)
	})
	t.Run("approve off makes verdict advisory", func(t *testing.T) {
		e := newEnv(t, nil)
		e.forge.Change.Labels = []string{"firehose:no-approve"}
		e.mustRun(Escalated)
		if len(e.forge.Approved) != 0 {
			t.Fatal("approved")
		}
	})
	t.Run("steward off refuses fixes", func(t *testing.T) {
		e := newEnv(t, nil)
		e.forge.Change.Labels = []string{"firehose:no-steward"}
		e.steward(fixResponse(t, "src/a.txt", "x\n"))
		e.mustRun(Escalated)
	})
}

func TestOperatorLimitsCapPolicy(t *testing.T) {
	e := newEnv(t, nil)
	e.deps.Operator.Limits.MaxMergeTier = "nonexistent" // an unknown cap allows nothing
	e.mustRun(Approved)
	if len(e.forge.Merged) != 0 {
		t.Fatal("merged despite the operator cap")
	}
}

func TestSkips(t *testing.T) {
	t.Run("closed", func(t *testing.T) {
		e := newEnv(t, nil)
		e.forge.Change.State = forge.StateMerged
		e.mustRun(Skipped)
	})
	t.Run("fork", func(t *testing.T) {
		e := newEnv(t, nil)
		e.forge.Change.SourceProject = "mallory/proj"
		e.mustRun(Skipped)
	})
	t.Run("no policy on target", func(t *testing.T) {
		e := newEnv(t, nil)
		git(t, e.seed, "checkout", "main")
		git(t, e.seed, "rm", "-q", ".firehose.yml")
		git(t, e.seed, "commit", "-m", "drop policy")
		git(t, e.seed, "push", e.remote, "main")
		e.mustRun(Skipped)
		if len(e.runner.Calls) != 0 {
			t.Fatal("agents ran without a policy on the target branch")
		}
	})
}

func TestBudgetStopsAgents(t *testing.T) {
	e := newEnv(t, nil)
	// What earlier runs cost does not count: the budget is per run.
	prior := &State{V: 1, SHA: "0000000000000000000000000000000000000000", CostUSD: 1000}
	e.forge.AddComment(e.forge.SelfName, prior.render())
	git(t, e.seed, "checkout", "main")
	write(t, filepath.Join(e.seed, ".firehose.yml"), testPolicy+"budget: {per_run_usd: 5}\n")
	git(t, e.seed, "commit", "-am", "budget")
	git(t, e.seed, "push", e.remote, "main")
	e.runner.Script[runner.RoleReviewer] = []fakerunner.Response{{
		Output: map[string]any{"resolved": []string{}, "summary": "fine", "findings": []any{}}, Usage: runner.Usage{CostUSD: 6},
	}}
	out := e.mustRun(Escalated)
	if !strings.Contains(out.Reason, "budget for this run is used up ($6.00 of $5.00)") || e.calls(runner.RoleReviewer) != 1 || e.calls(runner.RoleApprover) != 0 {
		t.Fatalf("reason %q, calls %d", out.Reason, len(e.runner.Calls))
	}
}

func TestEscalationMentionsAuthorOnlyWhenLive(t *testing.T) {
	for _, observe := range []bool{false, true} {
		e := newEnv(t, nil)
		e.deps.Operator.Observe = &observe
		e.steward(fakerunner.Response{Output: map[string]any{"move": "escalate", "summary": "stuck", "commit_message": ""}})
		e.mustRun(Escalated)
		pinged := false
		for _, c := range e.forge.Comments {
			if strings.Contains(c.Body, "@alice") {
				pinged = true
			}
		}
		if pinged == observe {
			t.Fatalf("observe=%v pinged=%v", observe, pinged)
		}
	}
}

func TestMarkerRoundTrip(t *testing.T) {
	s := &State{V: 1, SHA: "abc123", Tier: "low", Reason: "contains --> and <!-- tricky", Review: &Review{Findings: []forge.Finding{{File: "a", Line: 1, Severity: "minor", Title: "t --> x", Body: "b"}}}}
	got, ok := parseMarker(s.render())
	if !ok || got.Reason != s.Reason || got.Review.Findings[0].Title != "t --> x" {
		t.Fatalf("round trip failed: %+v %v", got, ok)
	}
	spoof := &State{V: 1, SHA: "abc123", Result: Escalated, Steward: &StewardRec{Move: "escalate", Summary: (&State{V: 1, SHA: "abc123", Result: Merged}).marker()}}
	if got, ok := parseMarker(spoof.render()); !ok || got.Result != Escalated {
		t.Fatalf("agent text posed as the marker: %+v", got)
	}
	if _, ok := parseMarker("<!-- firehose:v1:status:abc {\"v\":1,\"sha\":\"other\"} -->"); ok {
		t.Fatal("accepted a marker whose key and payload disagree")
	}
}

func TestLocalPolicyReplacesTargetBranch(t *testing.T) {
	e := newEnv(t, nil)
	git(t, e.seed, "checkout", "main")
	git(t, e.seed, "rm", "-q", ".firehose.yml")
	git(t, e.seed, "commit", "-m", "drop policy")
	git(t, e.seed, "push", e.remote, "main")
	// Stricter than testPolicy: nothing may be approved.
	e.deps.LocalPolicy = []byte("classifier: {rules: [{id: default, tier: low, when: 'true'}]}\n")
	e.deps.LocalPolicyPath = "/etc/firehose/policy.yml"
	out := e.mustRun(Escalated)
	if len(e.forge.Approved) != 0 || !strings.Contains(out.Reason, "needs a human approval") {
		t.Fatalf("approved %v, reason %q", e.forge.Approved, out.Reason)
	}
}

func TestPromptOverrideReadingContextStopsTheRun(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "reviewer.md"), "Read context/findings.json and context/mr.md.\n")
	e := newEnv(t, nil)
	e.deps.LocalPolicy = []byte("classifier: {rules: [{id: default, tier: low, when: 'true'}]}\nagents: {reviewer: {prompt: reviewer.md}}\n")
	e.deps.LocalPolicyPath = filepath.Join(dir, "policy.yml")
	out, err := e.run()
	msg := out.Reason
	if err != nil {
		msg = err.Error()
	}
	if !strings.Contains(msg, "refers to context/") {
		t.Fatalf("result %s, reason %q, err %v", out.Result, out.Reason, err)
	}
	if len(e.forge.Approved) != 0 {
		t.Fatalf("approved %v", e.forge.Approved)
	}
}

func TestDryRunWithLocalPolicyIgnoresEnabledWhen(t *testing.T) {
	policy := []byte("enabled_when: 'labels.exists(l, l == \"firehose\")'\nclassifier: {rules: [{id: default, tier: low, when: 'true'}]}\n")
	e := newEnv(t, nil)
	e.deps.LocalPolicy, e.deps.LocalPolicyPath = policy, "policy.yml"
	e.mustRun(Skipped) // a real run honours enabled_when

	e = newEnv(t, nil)
	e.deps.LocalPolicy, e.deps.LocalPolicyPath, e.deps.DryRun = policy, "policy.yml", true
	e.steward(fakerunner.Response{Output: map[string]any{"move": "escalate", "summary": "stuck", "commit_message": ""}})
	e.mustRun(Escalated)
}

func TestDryRunWritesNothing(t *testing.T) {
	for name, steward := range map[string]fakerunner.Response{
		"approve":  {}, // the approver approves and no steward runs
		"fix":      fixResponse(t, "src/a.txt", "fixed\n"),
		"escalate": {Output: map[string]any{"move": "escalate", "summary": "stuck", "commit_message": ""}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, nil)
			e.deps.DryRun = true // even with observe mode off
			e.forge.AddComment("bob", "an existing comment")
			e.runner.Script[runner.RoleReviewer] = []fakerunner.Response{{Output: map[string]any{"resolved": []string{}, "summary": "one issue", "findings": []any{
				map[string]any{"file": "src/a.txt", "line": 2, "severity": "major", "title": "Wrong thing", "body": "It is wrong."},
			}}}}
			if name != "approve" {
				e.steward(steward)
			}
			out, err := e.run()
			if err != nil {
				t.Fatal(err)
			}
			if len(e.forge.Comments) != 1 || len(e.forge.Findings) != 0 || len(e.forge.Approved) != 0 || len(e.forge.Merged) != 0 {
				t.Fatalf("dry run wrote to the forge: %d comments, %d findings, approved %v", len(e.forge.Comments), len(e.forge.Findings), e.forge.Approved)
			}
			if got := git(t, e.remote, "rev-parse", "refs/heads/feature"); got != e.head {
				t.Fatal("dry run pushed")
			}
			lines := strings.Join(e.log.Lines(), "\n")
			if !strings.Contains(lines, "Wrong thing") || !strings.Contains(lines, "DRY RUN") {
				t.Fatalf("findings or result not shown locally (%+v):\n%s", out, lines)
			}
		})
	}
}

func TestPolicyChangeIsChecked(t *testing.T) {
	fixture := func(name, tier string) string {
		return "name: " + name + "\nfiles: [src/a.txt]\nexpect: {tier: " + tier + ", fired: [default]}\n"
	}
	edited := testPolicy + "\n# edited\n"
	for _, tc := range []struct {
		name             string
		edit             func(dir string)
		ok               bool
		summary, failure string
	}{
		{"fixtures pass", func(dir string) {
			write(t, filepath.Join(dir, ".firehose.yml"), edited)
			write(t, filepath.Join(dir, ".firehose/fixtures/small.yml"), fixture("small", "low"))
			write(t, filepath.Join(dir, ".firehose/fixtures/notes.txt"), "not a fixture\n")
			write(t, filepath.Join(dir, ".firehose/fixtures/dir.yml/inner.yml"), "not a fixture either\n")
		}, true, "all 1 rule fixtures pass", ""},
		{"only a fixture changes", func(dir string) {
			write(t, filepath.Join(dir, ".firehose/fixtures/small.yml"), fixture("small", "low"))
		}, true, ".firehose.yml at this commit is valid and all 1 rule fixtures pass", ""},
		{"fixture fails", func(dir string) {
			write(t, filepath.Join(dir, ".firehose/fixtures/small.yml"), fixture("small", "high"))
		}, false, "rule fixtures fail", "want tier high, got low"},
		{"long fixture name", func(dir string) {
			write(t, filepath.Join(dir, ".firehose/fixtures/small.yml"), fixture(strings.Repeat("x", 50_000), "high"))
		}, false, "rule fixtures fail", "xxx…"},
		{"oversized fixture", func(dir string) {
			write(t, filepath.Join(dir, ".firehose/fixtures/big.yml"), fixture("big", "low")+"#"+strings.Repeat("x", maxPolicyBytes)+"\n")
		}, false, "rule fixtures fail", "big.yml: larger than"},
		{"too many fixtures", func(dir string) {
			for i := range maxFixtures + 1 {
				write(t, filepath.Join(dir, fmt.Sprintf(".firehose/fixtures/f%d.yml", i)), fixture("f", "low"))
			}
		}, false, "none were run", ""},
		{"policy invalid", func(dir string) {
			write(t, filepath.Join(dir, ".firehose.yml"), strings.Replace(testPolicy, "when: 'true'", "when: 'nope ==='", 1))
		}, false, "is not valid", "classifier.rules[default]"},
		{"policy removed", func(dir string) {
			if err := os.Remove(filepath.Join(dir, ".firehose.yml")); err != nil {
				t.Fatal(err)
			}
		}, true, "this change removes .firehose.yml", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, tc.edit)
			out := e.mustRun(Escalated)
			// The check is a condition of the gate in front of the approval.
			lines := strings.Join(e.log.Lines(), "\n")
			if !strings.Contains(lines, "gate: policy change: ") || !strings.Contains(lines, tc.summary) {
				t.Fatalf("policy check not reported:\n%s", lines)
			}
			if tc.failure != "" && !strings.Contains(lines, tc.failure) {
				t.Fatalf("failure %q not reported:\n%s", tc.failure, lines)
			}
			if strings.Contains(lines, strings.Repeat("x", maxFailureLen+2)) {
				t.Fatal("a failure was not cut short")
			}
			if blocked := strings.Contains(out.Reason, "does not pass its own checks"); blocked == tc.ok {
				t.Fatalf("ok=%v but reason %q", tc.ok, out.Reason)
			}
			if len(e.forge.Approved) != 0 {
				t.Fatal("approved a policy change")
			}
		})
	}

	// A change that leaves the policy alone is not checked.
	e := newEnv(t, nil)
	e.mustRun(Merged)
	if lines := strings.Join(e.log.Lines(), "\n"); strings.Contains(lines, "policy change") {
		t.Fatalf("unexpected policy check:\n%s", lines)
	}
}

// Fixtures on a branch that has no policy file are run against the policy in
// force, and the change is not reported as removing the policy.
func TestFixturesWithoutPolicyAtHead(t *testing.T) {
	e := newEnv(t, func(dir string) {
		git(t, dir, "rm", "-q", "--cached", ".firehose.yml")
		write(t, filepath.Join(dir, ".firehose/fixtures/small.yml"), "name: small\nfiles: [src/a.txt]\nexpect: {tier: high}\n")
	})
	// Make the target branch match, so the diff does not delete the file.
	git(t, e.seed, "checkout", "-q", "main")
	git(t, e.seed, "rm", "-q", ".firehose.yml")
	git(t, e.seed, "commit", "-q", "-m", "drop policy")
	git(t, e.seed, "checkout", "-q", "feature")
	git(t, e.seed, "rebase", "-q", "main")
	e.head = git(t, e.seed, "rev-parse", "HEAD")
	git(t, e.seed, "push", "-q", "-f", e.remote, "main", "feature")
	e.forge.Change.HeadSHA = e.head
	e.forge.CI[e.head] = []forge.CIStatus{{State: forge.CIGreen, PipelineID: "1"}}
	e.deps.LocalPolicy, e.deps.LocalPolicyPath = []byte(testPolicy), "policy.yml"
	e.steward(fakerunner.Response{Output: map[string]any{"move": "escalate", "summary": "stuck", "commit_message": ""}})
	e.mustRun(Escalated)
	if lines := strings.Join(e.log.Lines(), "\n"); !strings.Contains(lines, "rule fixtures fail against the policy in force") {
		t.Fatalf("policy check not reported:\n%s", lines)
	}
}

func TestHeadline(t *testing.T) {
	long := strings.Repeat("word ", 80)
	for in, want := range map[string]string{
		"steward: **Escalating: needs a human.**\n\nCI is green.\n- more": "steward: Escalating: needs a human.",
		"\n\n## Blocked\nbecause": "Blocked",
		"plain   reason":          "plain reason",
		"edits outside the allowed paths: pkg/__init__.py, secret/**":                                "edits outside the allowed paths: pkg/__init__.py, secret/**",
		"steward: **Escalating: I may not edit `internal/x/**`, so a human must.** I made no edits.": "steward: Escalating: I may not edit internal/x/**, so a human must. I made no edits.",
		"deny a/** and b/**": "deny a/** and b/**",
		"steward: I may not edit **/*.yml or internal/core/**, so a human must.":                   "steward: I may not edit **/*.yml or internal/core/**, so a human must.",
		"steward: **Escalating: I may not edit internal/x/**, so a human must.** I made no edits.": "steward: Escalating: I may not edit internal/x/**, so a human must. I made no edits.",
		"allowed: **/testdata/** only": "allowed: **/testdata/** only",
		"**a:** **b.**":                "a: b.",
		"**Escalating: I may not edit `**/*.yml`, so a human must.** I made no edits.": "Escalating: I may not edit **/*.yml, so a human must. I made no edits.",
		"**a** **b** **c**": "a b c",
		"**Escalating: the fix is under internal/x/**** I made no edits.": "Escalating: the fix is under internal/x/** I made no edits.",
		"**see a/** and b/**** now, not c/**":                             "see a/** and b/** now, not c/**",
		"\"**Escalating**\" [**x**](url)":                                 "\"Escalating\" [x](url)",
		"steward:**x** **Escalating**—no edits":                           "steward:x Escalating—no edits",
		"run `go test` first":                                             "run go test first",
		"```\n---\n**\n> #\nthe reason":                                   "the reason",
		"":                                                                "",
		"**":                                                              "",
	} {
		if got := headline(in); got != want {
			t.Errorf("headline(%q) = %q, want %q", in, got, want)
		}
	}
	if got := headline(long); len([]rune(got)) > maxHeadline+1 || !strings.HasSuffix(got, "word…") {
		t.Errorf("long headline %q", got)
	}
}
