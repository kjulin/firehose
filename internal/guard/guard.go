// Package guard stands between a driver (the run command, the watcher, a CI
// job) and core.Run. It answers one question, "should an iteration run on
// this merge request now?", so that no driver runs one twice on something
// firehose has already dealt with: every run costs agent calls.
//
// A guard decides whether core.Run is called, and nothing else. It cannot
// change what a run does. When it is wrong, firehose does nothing or runs
// once more than needed.
//
// What it knows is its own: a log of the runs that finished, kept in a
// directory on the machine (log.go). Nothing is read from what core wrote on
// the merge request. Where that directory lives, and whether it outlives the
// machine, is the driver's business.
package guard

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kjulin/firehose/internal/core"
	"github.com/kjulin/firehose/internal/forge"
)

// What a run saw is in two parts. Input is a hash of the merge request as
// people control it: the head commit, title and description, target branch,
// labels, draft and conflict state, and every comment that firehose did not
// write itself. CI is the result of CI the run ended with, empty when the run
// ended while CI was still running.
//
// Not part of it, on purpose: the target branch moving. Every merge would
// make an iteration due on every other open merge request.

// The conflict state is one of three values. A forge may not know it yet:
// GitHub computes it again, lazily, whenever either branch moves. "Not known"
// must not read as "no conflicts", or every merge to the target branch would
// look like a change on every merge request that has a conflict.
const conflictsUnknown = "unknown"

func conflicts(cr forge.ChangeRequest) string {
	if cr.ConflictsUnknown {
		return conflictsUnknown
	}
	return fmt.Sprint(cr.HasConflicts)
}

// input is the hash of the merge request, with the conflict state given.
func input(cr forge.ChangeRequest, comments []forge.Comment, self, conflicts string) string {
	h := sha256.New()
	field := func(parts ...string) {
		for _, p := range parts {
			fmt.Fprintf(h, "%d:%s,", len(p), p)
		}
		h.Write([]byte{'\n'})
	}
	labels := slices.Clone(cr.Labels)
	slices.Sort(labels)
	field(cr.HeadSHA, cr.TargetBranch, cr.Title, cr.Description)
	field(labels...)
	field(fmt.Sprint(cr.Draft), conflicts)
	for _, c := range comments {
		// Firehose's own comments are what a run wrote, not what it saw.
		if c.System || c.Author == self {
			continue
		}
		field(c.ID, c.Author, c.Body, fmt.Sprint(c.Resolved))
	}
	return hex.EncodeToString(h.Sum(nil)[:12])
}

// Due is the answer to "should an iteration run on this merge request now?".
type Due struct {
	Due   bool
	Why   string // one line, for the log
	Head  string // head commit the answer is about
	Input string // hash of what was seen; equal values mean nothing a person controls has changed

	seen string // the hash to log for a run that starts now
}

// Check reports whether an iteration is due. It reads the merge request, its
// comments and, when needed, its CI state, and the log; it writes nothing and
// runs no agent. observe says whether a run would only observe now.
func Check(ctx context.Context, f forge.Forge, ref forge.ChangeRef, observe bool, log Log) (Due, error) {
	cr, err := f.GetChange(ctx, ref)
	if err != nil {
		return Due{}, err
	}
	d := Due{Head: cr.HeadSHA}
	if cr.State != forge.StateOpen {
		d.Why = "merge request is " + string(cr.State)
		return d, nil
	}
	self, err := f.Self(ctx)
	if err != nil {
		return d, err
	}
	comments, err := f.ListComments(ctx, ref)
	if err != nil {
		return d, err
	}
	// While the conflict state is not known, Input assumes no conflicts, which
	// is what most merge requests turn out to have: the value a driver
	// remembers then stays the same when the forge has worked it out.
	d.Input = input(cr, comments, self, fmt.Sprint(cr.HasConflicts))
	d.seen = input(cr, comments, self, conflicts(cr))
	last, err := log.last(ref, cr.HeadSHA)
	if err != nil {
		return d, err
	}
	changed := true
	if last != nil && sameInput(last.Input, cr, comments, self) {
		changed, d.Input = false, last.Input
	}
	switch {
	case last == nil:
		d.Due, d.Why = true, "no run on "+short(cr.HeadSHA)+" yet"
	case last.Observe && !observe:
		d.Due, d.Why = true, "the last run only observed"
	case (last.Result == core.Approved || last.Result == core.Merged) && !last.Observe:
		// Firehose is done with such a commit.
		d.Why = "already " + strings.ToLower(string(last.Result)) + " for this commit"
	case changed:
		d.Due, d.Why = true, "the merge request changed since the last run"
	default:
		d.Why = "nothing changed since " + string(last.Result)
		if last.CI == "" {
			break
		}
		ci, err := f.CIStatus(ctx, ref, cr.HeadSHA)
		if err != nil {
			return d, err
		}
		// A pipeline that is running again will end; that is when to look.
		if ci.State != forge.CIRunning && string(ci.State) != last.CI {
			d.Due, d.Why = true, fmt.Sprintf("CI changed from %s to %s", last.CI, ci.State)
		}
	}
	return d, nil
}

// sameInput reports whether logged is the hash of the merge request as it is
// now. A conflict state that was not known, then or now, is not a
// difference: only a known state that differs from a known state is.
func sameInput(logged string, cr forge.ChangeRequest, comments []forge.Comment, self string) bool {
	states := []string{conflicts(cr), conflictsUnknown}
	if cr.ConflictsUnknown {
		states = []string{"true", "false", conflictsUnknown}
	}
	for _, c := range states {
		if logged == input(cr, comments, self, c) {
			return true
		}
	}
	return false
}

// RunIfDue calls run when an iteration is due, and logs how it ended. When
// none is due it returns the answer and a zero Outcome, and run is not
// called. The check, the run and the log entry happen under one lock per
// merge request.
//
// The merge request is hashed before the run. What changes on it while the
// run is under way makes the next check say "changed", which costs a run and
// never hides a change.
func RunIfDue(ctx context.Context, f forge.Forge, ref forge.ChangeRef, observe bool, log Log,
	run func(context.Context) (core.Outcome, error)) (core.Outcome, Due, error) {
	return Run(ctx, f, ref, observe, false, log, run)
}

// Run is RunIfDue, except that with force it calls run whether or not an
// iteration is due. A forced run still takes the lock and is logged like any
// other, so the next check knows what it did.
func Run(ctx context.Context, f forge.Forge, ref forge.ChangeRef, observe, force bool, log Log,
	run func(context.Context) (core.Outcome, error)) (core.Outcome, Due, error) {
	unlock, err := log.lock(ref)
	if err != nil {
		return core.Outcome{}, Due{}, err
	}
	defer unlock()
	due, err := Check(ctx, f, ref, observe, log)
	if err != nil {
		return core.Outcome{}, due, err
	}
	if force && !due.Due {
		due.Due, due.Why = true, "forced; "+due.Why
	}
	if !due.Due {
		return core.Outcome{}, due, nil
	}
	out, err := run(ctx)
	if err != nil {
		return out, due, err
	}
	// Only a run that dealt with the commit the check was about is one to
	// remember. A skipped or superseded run did not deal with any, and a run
	// that failed is due again.
	dealt := out.Result == core.Pushed || out.Result == core.Approved || out.Result == core.Merged || out.Result == core.Escalated
	if dealt && out.SHA == due.Head {
		err = log.add(ref, Record{SHA: out.SHA, Input: due.seen, Result: out.Result, Observe: observe, CI: out.CI, At: time.Now().UTC()})
	}
	return out, due, err
}

func short(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}
