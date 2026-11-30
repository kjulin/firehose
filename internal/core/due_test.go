package core

import (
	"context"
	"strings"
	"testing"

	"github.com/kjulin/firehose/internal/forge"
	"github.com/kjulin/firehose/internal/runner"
	fakerunner "github.com/kjulin/firehose/internal/runner/fake"
)

func (e *env) check(observe bool) Due {
	e.t.Helper()
	d, err := Check(context.Background(), e.forge, e.forge.Change.Ref, observe)
	if err != nil {
		e.t.Fatal(err)
	}
	if d.Head != e.forge.Change.HeadSHA {
		e.t.Fatalf("head = %q", d.Head)
	}
	return d
}

func (e *env) wantDue(why string) {
	e.t.Helper()
	if d := e.check(false); !d.Due || !strings.Contains(d.Why, why) {
		e.t.Fatalf("due = %v (%s), want due with %q", d.Due, d.Why, why)
	}
}

func (e *env) wantNotDue(why string) {
	e.t.Helper()
	if d := e.check(false); d.Due || !strings.Contains(d.Why, why) {
		e.t.Fatalf("due = %v (%s), want not due with %q", d.Due, d.Why, why)
	}
}

// escalating makes every run end in an escalation, which leaves the merge
// request open with a finished state.
func escalating(t *testing.T) *env {
	e := newEnv(t, nil)
	esc := fakerunner.Response{Output: map[string]any{"move": "escalate", "summary": "A person must decide.", "commit_message": ""}}
	e.steward(esc, esc, esc, esc, esc, esc, esc, esc)
	return e
}

func TestCheckBeforeAndAfterARun(t *testing.T) {
	e := escalating(t)
	e.wantDue("no run on " + short(e.head) + " yet")
	e.mustRun(Escalated)
	e.wantNotDue("nothing changed since ESCALATED")
	// Checking changes nothing and costs no agent call.
	calls := len(e.runner.Calls)
	for i := 0; i < 3; i++ {
		e.wantNotDue("nothing changed")
	}
	if len(e.runner.Calls) != calls {
		t.Fatal("a check ran an agent")
	}
}

func TestCheckIsDueWhenAPersonChangesSomething(t *testing.T) {
	changes := map[string]func(e *env){
		"comment":           func(e *env) { e.forge.AddComment("alice", "What about the cache?") },
		"review thread":     func(e *env) { e.forge.AddThread("alice", "Please rename this.", false) },
		"label":             func(e *env) { e.forge.Change.Labels = append(e.forge.Change.Labels, "urgent") },
		"description":       func(e *env) { e.forge.Change.Description = "Now with a reason." },
		"title":             func(e *env) { e.forge.Change.Title = "Change, really" },
		"draft":             func(e *env) { e.forge.Change.Draft = true },
		"conflict":          func(e *env) { e.forge.Change.HasConflicts = true },
		"resolved a thread": nil, // set up below
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			e := escalating(t)
			if name == "resolved a thread" {
				e.forge.AddThread("alice", "Please rename this.", false)
				change = func(e *env) { e.forge.Comments[0].Resolved = true }
			}
			e.mustRun(Escalated)
			e.wantNotDue("nothing changed")
			change(e)
			e.wantDue("the merge request changed since the last run")
			// The next run records the new state, and that settles it again.
			e.mustRun(Escalated)
			e.wantNotDue("nothing changed")
		})
	}
}

// Firehose's own comments, and reordered labels, are not a change.
func TestCheckIgnoresWhatFirehoseWroteItself(t *testing.T) {
	e := escalating(t)
	e.forge.Change.Labels = []string{"b", "a"}
	e.mustRun(Escalated)
	e.forge.AddComment(e.forge.SelfName, "a note by firehose")
	e.forge.Change.Labels = []string{"a", "b"}
	e.wantNotDue("nothing changed")
}

func TestCheckFollowsCI(t *testing.T) {
	e := escalating(t)
	e.forge.CI[e.head] = []forge.CIStatus{{State: forge.CIRed, PipelineID: "1"}}
	e.mustRun(Escalated)
	e.wantNotDue("nothing changed")
	// Someone restarts the pipeline: not yet, it will finish.
	e.forge.CI[e.head] = []forge.CIStatus{{State: forge.CIRunning, PipelineID: "2"}}
	e.wantNotDue("nothing changed")
	e.forge.CI[e.head] = []forge.CIStatus{{State: forge.CIGreen, PipelineID: "2"}}
	e.wantDue("CI changed from red to green")
}

// A run that ended while CI was still running does not depend on its result.
func TestCheckIgnoresCIWhenTheRunEndedBeforeItFinished(t *testing.T) {
	e := newEnv(t, nil)
	e.forge.CI[e.head] = []forge.CIStatus{{State: forge.CIRunning, PipelineID: "9"}}
	e.runner.Script[runner.RoleReviewer] = []fakerunner.Response{{Output: map[string]any{"nonsense": true}}}
	out, err := e.run()
	if err != nil || out.Result != Escalated {
		t.Fatalf("run: %+v, %v", out, err)
	}
	e.forge.CI[e.head] = []forge.CIStatus{{State: forge.CIRed, PipelineID: "9"}}
	e.wantNotDue("nothing changed")
}

func TestCheckOtherStates(t *testing.T) {
	t.Run("new head", func(t *testing.T) {
		e := escalating(t)
		e.mustRun(Escalated)
		e.forge.SetHead(movedHead)
		e.wantDue("no run on " + short(movedHead) + " yet")
	})
	t.Run("retargeted", func(t *testing.T) {
		e := escalating(t)
		e.mustRun(Escalated)
		e.forge.Change.TargetBranch = "release"
		e.wantDue("the merge request changed since the last run")
	})
	t.Run("failed run", func(t *testing.T) {
		// A run that fails leaves no record, so the commit is due again.
		e := newEnv(t, nil)
		e.forge.Err["Approve"] = context.DeadlineExceeded
		if _, err := e.run(); err == nil {
			t.Fatal("expected an error")
		}
		e.wantDue("no run on " + short(e.head) + " yet")
	})
	t.Run("observed, now live", func(t *testing.T) {
		e := newEnv(t, nil)
		e.deps.Operator.Observe = nil
		e.mustRun(Merged)
		if d := e.check(true); d.Due {
			t.Fatalf("still observing, but due: %s", d.Why)
		}
		e.wantDue("the last run only observed")
	})
	t.Run("closed", func(t *testing.T) {
		e := newEnv(t, nil)
		e.mustRun(Merged)
		e.wantNotDue("merge request is merged")
	})
	t.Run("state from before this was recorded", func(t *testing.T) {
		e := newEnv(t, nil)
		old := &State{V: 1, SHA: e.head, Result: Escalated}
		e.forge.AddComment(e.forge.SelfName, old.render())
		e.forge.AddComment("alice", "anything")
		e.wantNotDue("no record of what the run saw")
	})
	t.Run("a state someone else posted is not firehose's", func(t *testing.T) {
		e := newEnv(t, nil)
		forged := &State{V: 1, SHA: e.head, Result: Merged, Input: "x"}
		e.forge.AddComment("mallory", forged.render())
		e.wantDue("no run on")
	})
}

// A commit firehose approved live needs no further run, whatever happens on
// the merge request afterwards. Run itself would run again in full if asked;
// that it is not asked is Check's job.
func TestCheckIsNotDueAfterALiveApproval(t *testing.T) {
	e := newEnv(t, nil)
	e.forge.Change.Labels = []string{"firehose:no-merge"}
	e.mustRun(Approved)
	e.wantNotDue("already approved for this commit")
	e.forge.AddComment("alice", "Thanks!")
	e.wantNotDue("already approved for this commit")
	e.forge.CI[e.head] = []forge.CIStatus{{State: forge.CIRed, PipelineID: "2"}}
	e.wantNotDue("already approved for this commit")
	// A push is a new commit, with no run yet.
	e.forge.SetHead(movedHead)
	e.wantDue("no run on " + short(movedHead) + " yet")
}

// A commit recorded as superseded has no record of what the run saw. When
// it is the head again, Run starts over on it, so it is due.
func TestCheckIsDueWhenASupersededCommitIsTheHeadAgain(t *testing.T) {
	e := newEnv(t, nil)
	e.forge.CI[e.head] = []forge.CIStatus{{State: forge.CIRunning, PipelineID: "1"}}
	e.forge.OnCIStatus = func(n int) {
		if n == 2 {
			e.forge.SetHead(movedHead)
		}
	}
	e.mustRun(Superseded)
	e.forge.OnCIStatus = nil
	e.forge.SetHead(e.head)
	e.wantDue(short(e.head) + " is the head again")
}

// GitHub does not know the conflict state for a while after either branch
// moved. That is not a change, in either direction; a known state that
// differs from the known state the run saw is one.
func TestCheckWhileTheConflictStateIsNotKnown(t *testing.T) {
	t.Run("the run saw a conflict", func(t *testing.T) {
		e := escalating(t)
		e.forge.Change.HasConflicts = true
		e.mustRun(Escalated)
		recorded := e.check(false).Input
		// The target branch moved: the forge computes it again.
		e.forge.Change.HasConflicts, e.forge.Change.ConflictsUnknown = false, true
		e.wantNotDue("nothing changed")
		if got := e.check(false).Input; got != recorded {
			t.Fatalf("input = %q while not known, want the recorded %q", got, recorded)
		}
		e.forge.Change.HasConflicts, e.forge.Change.ConflictsUnknown = true, false
		e.wantNotDue("nothing changed")
		// The conflict is gone.
		e.forge.Change.HasConflicts = false
		e.wantDue("the merge request changed since the last run")
	})
	t.Run("the run did not know", func(t *testing.T) {
		for _, conflict := range []bool{true, false} {
			e := escalating(t)
			e.forge.Change.ConflictsUnknown = true
			e.mustRun(Escalated)
			e.wantNotDue("nothing changed")
			e.forge.Change.HasConflicts, e.forge.Change.ConflictsUnknown = conflict, false
			e.wantNotDue("nothing changed")
		}
	})
	t.Run("another change still counts", func(t *testing.T) {
		e := escalating(t)
		e.forge.Change.HasConflicts = true
		e.mustRun(Escalated)
		e.forge.Change.HasConflicts, e.forge.Change.ConflictsUnknown = false, true
		e.forge.AddComment("alice", "What about the cache?")
		e.wantDue("the merge request changed since the last run")
	})
	// Without a run to compare with, the watcher compares the input with
	// the one it remembers. It must not move when the state becomes known
	// and there is no conflict.
	t.Run("no run yet", func(t *testing.T) {
		e := escalating(t)
		e.forge.Change.ConflictsUnknown = true
		before := e.check(false).Input
		e.forge.Change.ConflictsUnknown = false
		if got := e.check(false).Input; got != before {
			t.Fatalf("input = %q once known, %q before", got, before)
		}
	})
}
