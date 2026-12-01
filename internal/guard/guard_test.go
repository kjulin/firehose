package guard

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/kjulin/firehose/internal/core"
	"github.com/kjulin/firehose/internal/forge"
	"github.com/kjulin/firehose/internal/forge/fake"
)

const (
	head      = "1111111111111111111111111111111111111111"
	movedHead = "2222222222222222222222222222222222222222"
)

// env is a merge request, a log, and a run that ends as the test says.
type env struct {
	t     *testing.T
	forge *fake.Forge
	log   Log

	result  core.Result // how the next run ends
	ci      string      // the CI result it ends with
	err     error       // or the error it fails with
	observe bool
	during  func() // called while the run is under way
	runs    int
}

func newEnv(t *testing.T) *env {
	f := fake.New(forge.ChangeRequest{
		Ref: forge.ChangeRef{Project: "group/proj", IID: 7}, Title: "Change", HeadSHA: head,
		TargetBranch: "main", State: forge.StateOpen, Author: "alice",
	})
	return &env{t: t, forge: f, log: Log{Dir: t.TempDir()}, result: core.Escalated}
}

// run is one call of the guard, as a driver makes it.
func (e *env) run() (core.Outcome, Due) {
	e.t.Helper()
	out, due, err := RunIfDue(context.Background(), e.forge, e.forge.Change.Ref, e.observe, e.log, func(context.Context) (core.Outcome, error) {
		e.runs++
		sha := e.forge.Change.HeadSHA
		if e.during != nil {
			e.during()
		}
		return core.Outcome{Result: e.result, SHA: sha, CI: e.ci}, e.err
	})
	if err != nil && !errors.Is(err, e.err) {
		e.t.Fatal(err)
	}
	return out, due
}

func (e *env) check(observe bool) Due {
	e.t.Helper()
	d, err := Check(context.Background(), e.forge, e.forge.Change.Ref, observe, e.log)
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
	if d := e.check(e.observe); !d.Due || !strings.Contains(d.Why, why) {
		e.t.Fatalf("due = %v (%s), want due with %q", d.Due, d.Why, why)
	}
}

func (e *env) wantNotDue(why string) {
	e.t.Helper()
	if d := e.check(e.observe); d.Due || !strings.Contains(d.Why, why) {
		e.t.Fatalf("due = %v (%s), want not due with %q", d.Due, d.Why, why)
	}
}

// Two events for one commit: the second run does not happen.
func TestTheSameCommitIsNotRunTwice(t *testing.T) {
	e := newEnv(t)
	e.result = core.Approved
	if out, due := e.run(); !due.Due || out.Result != core.Approved {
		t.Fatalf("first run: %+v, %+v", out, due)
	}
	out, due := e.run()
	if due.Due || out.Result != "" || e.runs != 1 {
		t.Fatalf("second run: %+v, %+v, %d runs", out, due, e.runs)
	}
	if !strings.Contains(due.Why, "already approved for this commit") {
		t.Fatalf("why = %q", due.Why)
	}
}

func TestCheckBeforeAndAfterARun(t *testing.T) {
	e := newEnv(t)
	e.wantDue("no run on " + short(head) + " yet")
	e.run()
	e.wantNotDue("nothing changed since ESCALATED")
	// Checking changes nothing and runs nothing.
	for i := 0; i < 3; i++ {
		e.wantNotDue("nothing changed")
	}
	if e.runs != 1 {
		t.Fatalf("%d runs", e.runs)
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
		"retargeted":        func(e *env) { e.forge.Change.TargetBranch = "release" },
		"resolved a thread": nil, // set up below
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			if name == "resolved a thread" {
				e.forge.AddThread("alice", "Please rename this.", false)
				change = func(e *env) { e.forge.Comments[0].Resolved = true }
			}
			e.run()
			e.wantNotDue("nothing changed")
			change(e)
			e.wantDue("the merge request changed since the last run")
			// The next run is logged with the new state, and that settles it.
			e.run()
			e.wantNotDue("nothing changed")
			if e.runs != 2 {
				t.Fatalf("%d runs", e.runs)
			}
		})
	}
}

// Firehose's own comments, and reordered labels, are not a change.
func TestCheckIgnoresWhatFirehoseWroteItself(t *testing.T) {
	e := newEnv(t)
	e.forge.Change.Labels = []string{"b", "a"}
	e.during = func() { e.forge.AddComment(e.forge.SelfName, "### Firehose · ESCALATED") }
	e.run()
	e.forge.AddComment(e.forge.SelfName, "a note by firehose")
	e.forge.Change.Labels = []string{"a", "b"}
	e.wantNotDue("nothing changed")
}

// What a person does while a run is under way is not in the hash the run is
// logged with, so it makes the next check say "changed".
func TestAChangeDuringTheRunMakesTheNextOneDue(t *testing.T) {
	e := newEnv(t)
	e.during = func() { e.forge.AddComment("alice", "Wait, one more thing.") }
	e.run()
	e.wantDue("the merge request changed since the last run")
}

func TestCheckFollowsCI(t *testing.T) {
	e := newEnv(t)
	e.ci = "red"
	e.forge.CI[head] = []forge.CIStatus{{State: forge.CIRed, PipelineID: "1"}}
	e.run()
	e.wantNotDue("nothing changed")
	// Someone restarts the pipeline: not yet, it will finish.
	e.forge.CI[head] = []forge.CIStatus{{State: forge.CIRunning, PipelineID: "2"}}
	e.wantNotDue("nothing changed")
	e.forge.CI[head] = []forge.CIStatus{{State: forge.CIGreen, PipelineID: "2"}}
	e.wantDue("CI changed from red to green")
}

// A run that ended while CI was still running does not depend on its result.
func TestCheckIgnoresCIWhenTheRunEndedBeforeItFinished(t *testing.T) {
	e := newEnv(t)
	e.forge.CI[head] = []forge.CIStatus{{State: forge.CIRunning, PipelineID: "9"}}
	e.run()
	e.forge.CI[head] = []forge.CIStatus{{State: forge.CIRed, PipelineID: "9"}}
	e.wantNotDue("nothing changed")
}

func TestRunsThatAreNotLogged(t *testing.T) {
	t.Run("failed", func(t *testing.T) {
		e := newEnv(t)
		e.err = errors.New("the forge is down")
		e.run()
		e.wantDue("no run on " + short(head) + " yet")
	})
	t.Run("skipped", func(t *testing.T) {
		e := newEnv(t)
		e.result = core.Skipped
		e.run()
		e.wantDue("no run on " + short(head) + " yet")
	})
	// When its commit is the head again, nothing has dealt with it.
	t.Run("superseded", func(t *testing.T) {
		e := newEnv(t)
		e.result = core.Superseded
		e.during = func() { e.forge.SetHead(movedHead) }
		e.run()
		e.forge.SetHead(head)
		e.wantDue("no run on " + short(head) + " yet")
	})
}

func TestCheckOtherStates(t *testing.T) {
	t.Run("new head", func(t *testing.T) {
		e := newEnv(t)
		e.run()
		e.forge.SetHead(movedHead)
		e.wantDue("no run on " + short(movedHead) + " yet")
	})
	t.Run("observed, now live", func(t *testing.T) {
		e := newEnv(t)
		e.observe, e.result = true, core.Approved
		e.run()
		e.wantNotDue("nothing changed since APPROVED")
		e.observe = false
		e.wantDue("the last run only observed")
	})
	t.Run("closed", func(t *testing.T) {
		e := newEnv(t)
		e.forge.Change.State = forge.StateMerged
		e.wantNotDue("merge request is merged")
		if _, due := e.run(); due.Due || e.runs != 0 {
			t.Fatalf("ran on a merged merge request: %+v", due)
		}
	})
	t.Run("a damaged log costs a run, not an error", func(t *testing.T) {
		e := newEnv(t)
		e.run()
		if err := os.WriteFile(e.log.path(e.forge.Change.Ref), []byte("not json\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		e.wantDue("no run on " + short(head) + " yet")
	})
}

// A commit firehose approved live needs no further run, whatever happens on
// the merge request afterwards.
func TestCheckIsNotDueAfterALiveApproval(t *testing.T) {
	e := newEnv(t)
	e.result, e.ci = core.Approved, "green"
	e.run()
	e.wantNotDue("already approved for this commit")
	e.forge.AddComment("alice", "Thanks!")
	e.wantNotDue("already approved for this commit")
	e.forge.CI[head] = []forge.CIStatus{{State: forge.CIRed, PipelineID: "2"}}
	e.wantNotDue("already approved for this commit")
	// A push is a new commit, with no run yet.
	e.forge.SetHead(movedHead)
	e.wantDue("no run on " + short(movedHead) + " yet")
}

// A forced run skips the due check, not the log: after it approved a commit,
// the next event on that commit does not run again.
func TestAForcedRunIsLogged(t *testing.T) {
	e := newEnv(t)
	e.ci = "red"
	e.forge.CI[head] = []forge.CIStatus{{State: forge.CIRed, PipelineID: "1"}}
	e.run()
	e.wantNotDue("nothing changed since ESCALATED")
	forced := func() (core.Outcome, Due) {
		t.Helper()
		out, due, err := Run(context.Background(), e.forge, e.forge.Change.Ref, false, true, e.log, func(context.Context) (core.Outcome, error) {
			e.runs++
			return core.Outcome{Result: e.result, SHA: e.forge.Change.HeadSHA, CI: e.ci}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return out, due
	}
	// CI goes green and someone re-runs the job.
	e.forge.CI[head] = []forge.CIStatus{{State: forge.CIGreen, PipelineID: "2"}}
	e.result, e.ci = core.Approved, "green"
	if out, due := forced(); !due.Due || out.Result != core.Approved || e.runs != 2 {
		t.Fatalf("forced run: %+v, %+v, %d runs", out, due, e.runs)
	}
	e.wantNotDue("already approved for this commit")
	if _, due := e.run(); due.Due || e.runs != 2 {
		t.Fatalf("ran again after a forced approval: %+v, %d runs", due, e.runs)
	}
	// Forced again, it runs even though nothing is due.
	if _, due := forced(); !due.Due || !strings.HasPrefix(due.Why, "forced") || e.runs != 3 {
		t.Fatalf("second forced run: %+v, %d runs", due, e.runs)
	}
}

// One merge request is checked and run by one process at a time.
func TestASecondProcessIsTurnedAway(t *testing.T) {
	e := newEnv(t)
	var inner error
	e.during = func() {
		_, _, inner = RunIfDue(context.Background(), e.forge, e.forge.Change.Ref, false, e.log, func(context.Context) (core.Outcome, error) {
			t.Error("ran inside another run")
			return core.Outcome{}, nil
		})
	}
	e.run()
	if !errors.Is(inner, ErrBusy) {
		t.Fatalf("err = %v, want ErrBusy", inner)
	}
}

// GitHub does not know the conflict state for a while after either branch
// moved. That is not a change, in either direction; a known state that
// differs from the known state the run saw is one.
func TestCheckWhileTheConflictStateIsNotKnown(t *testing.T) {
	t.Run("the run saw a conflict", func(t *testing.T) {
		e := newEnv(t)
		e.forge.Change.HasConflicts = true
		e.run()
		logged := e.check(false).Input
		// The target branch moved: the forge computes it again.
		e.forge.Change.HasConflicts, e.forge.Change.ConflictsUnknown = false, true
		e.wantNotDue("nothing changed")
		if got := e.check(false).Input; got != logged {
			t.Fatalf("input = %q while not known, want the logged %q", got, logged)
		}
		e.forge.Change.HasConflicts, e.forge.Change.ConflictsUnknown = true, false
		e.wantNotDue("nothing changed")
		// The conflict is gone.
		e.forge.Change.HasConflicts = false
		e.wantDue("the merge request changed since the last run")
	})
	t.Run("the run did not know", func(t *testing.T) {
		for _, conflict := range []bool{true, false} {
			e := newEnv(t)
			e.forge.Change.ConflictsUnknown = true
			e.run()
			e.wantNotDue("nothing changed")
			e.forge.Change.HasConflicts, e.forge.Change.ConflictsUnknown = conflict, false
			e.wantNotDue("nothing changed")
		}
	})
	t.Run("another change still counts", func(t *testing.T) {
		e := newEnv(t)
		e.forge.Change.HasConflicts = true
		e.run()
		e.forge.Change.HasConflicts, e.forge.Change.ConflictsUnknown = false, true
		e.forge.AddComment("alice", "What about the cache?")
		e.wantDue("the merge request changed since the last run")
	})
	// Without a run to compare with, the watcher compares the input with
	// the one it remembers. It must not move when the state becomes known
	// and there is no conflict.
	t.Run("no run yet", func(t *testing.T) {
		e := newEnv(t)
		e.forge.Change.ConflictsUnknown = true
		before := e.check(false).Input
		e.forge.Change.ConflictsUnknown = false
		if got := e.check(false).Input; got != before {
			t.Fatalf("input = %q once known, %q before", got, before)
		}
	})
}
