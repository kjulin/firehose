package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	"github.com/kjulin/firehose/internal/forge"
)

// A watcher must not run an iteration again on something firehose has already
// dealt with: every run costs agent calls. So each finished iteration records
// what it saw, and a new one is due only when that has changed.
//
// What it saw is in two parts. Input is a hash of the merge request as people
// control it: the head commit, title and description, target branch, labels,
// draft and conflict state, and every comment that firehose did not write
// itself. CI is the result of CI the run ended with, empty when the run ended
// while CI was still running.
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

// input returns the hash that Input records.
func input(cr forge.ChangeRequest, comments []forge.Comment, self string) string {
	return inputWith(cr, comments, self, conflicts(cr))
}

// inputWith is input with the conflict state given.
func inputWith(cr forge.ChangeRequest, comments []forge.Comment, self, conflicts string) string {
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
		// Without firehose's markers, and without comments that are nothing
		// else: that is how a run sees the comments (see newCommentRecs).
		body := stripMarkers(c.Body)
		if c.System || c.Author == self || body == "" {
			continue
		}
		field(c.ID, c.Author, body, fmt.Sprint(c.Resolved))
	}
	return hex.EncodeToString(h.Sum(nil)[:12])
}

// Due is the answer to "should an iteration run on this merge request now?".
type Due struct {
	Due   bool
	Why   string // one line, for the log
	Head  string // head commit the answer is about
	Input string // hash of what was seen; equal values mean nothing a person controls has changed
}

// Check reports whether an iteration is due. It reads the merge request, its
// comments and, when needed, its CI state; it writes nothing and runs no
// agent. observe says whether a run would only observe now.
func Check(ctx context.Context, f forge.Forge, ref forge.ChangeRef, observe bool) (Due, error) {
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
	// is what most merge requests turn out to have: the value the watcher
	// remembers then stays the same when the forge has worked it out.
	d.Input = inputWith(cr, comments, self, fmt.Sprint(cr.HasConflicts))
	st := loadStates(comments, self)[cr.HeadSHA]
	changed := true
	if st != nil && st.Input != "" && sameInput(st.Input, cr, comments, self) {
		changed, d.Input = false, st.Input
	}
	switch {
	case st == nil:
		d.Due, d.Why = true, "no run on "+short(cr.HeadSHA)+" yet"
	case st.Result == "":
		// Only a version that posted its progress leaves such a record. A
		// run that fails now leaves none, and is due as "no run yet".
		d.Due, d.Why = true, "the last run on "+short(cr.HeadSHA)+" did not finish"
	case st.Observe && !observe:
		d.Due, d.Why = true, "the last run only observed"
	case st.Result == Superseded:
		// Recorded for a commit that was no longer the head, without what the
		// run saw. Run starts over when the commit is the head again.
		d.Due, d.Why = true, short(cr.HeadSHA)+" is the head again"
	case (st.Result == Approved || st.Result == Merged) && !st.Observe:
		// Firehose is done with such a commit. Run would run again in full
		// if asked; that it is not asked is decided here.
		d.Why = "already " + strings.ToLower(string(st.Result)) + " for this commit"
	case st.Input == "":
		// Recorded by a version that did not keep what it saw. Running again
		// on a guess would cost more than waiting for the next push.
		d.Why = "already " + strings.ToLower(string(st.Result)) + " (no record of what the run saw)"
	case changed:
		d.Due, d.Why = true, "the merge request changed since the last run"
	default:
		d.Why = "nothing changed since " + string(st.Result)
		if st.CI == "" {
			break
		}
		ci, err := f.CIStatus(ctx, ref, cr.HeadSHA)
		if err != nil {
			return d, err
		}
		// A pipeline that is running again will end; that is when to look.
		if ci.State != forge.CIRunning && string(ci.State) != st.CI {
			d.Due, d.Why = true, fmt.Sprintf("CI changed from %s to %s", st.CI, ci.State)
		}
	}
	return d, nil
}

// sameInput reports whether recorded is the hash of the merge request as it
// is now. A conflict state that was not known, then or now, is not a
// difference: only a known state that differs from a known state is.
func sameInput(recorded string, cr forge.ChangeRequest, comments []forge.Comment, self string) bool {
	states := []string{conflicts(cr), conflictsUnknown}
	if cr.ConflictsUnknown {
		states = []string{"true", "false", conflictsUnknown}
	}
	for _, c := range states {
		if recorded == inputWith(cr, comments, self, c) {
			return true
		}
	}
	return false
}
