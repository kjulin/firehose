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
// itself. CI is the state of CI the run ended with, empty when the run ended
// before it looked at CI.
//
// Not part of it, on purpose: the target branch moving. Every merge would
// make an iteration due on every other open merge request.

// input returns the hash that Input records.
func input(cr forge.ChangeRequest, comments []forge.Comment, self string) string {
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
	field(fmt.Sprint(cr.Draft), fmt.Sprint(cr.HasConflicts))
	for _, c := range comments {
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
	d.Input = input(cr, comments, self)
	st := loadStates(comments, self)[cr.HeadSHA]
	switch {
	case st == nil:
		d.Due, d.Why = true, "no run on "+short(cr.HeadSHA)+" yet"
	case st.Result == "":
		d.Due, d.Why = true, "the last run on "+short(cr.HeadSHA)+" did not finish"
	case st.Observe && !observe:
		d.Due, d.Why = true, "the last run only observed"
	case st.Input == "":
		// Recorded by a version that did not keep what it saw. Running again
		// on a guess would cost more than waiting for the next push.
		d.Why = "already " + strings.ToLower(string(st.Result)) + " (no record of what the run saw)"
	case st.Input != d.Input:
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
