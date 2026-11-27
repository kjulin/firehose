package core

import (
	"context"
	"sort"

	"github.com/kjulin/firehose/internal/forge"
)

// Status is what firehose has recorded on a change request.
type Status struct {
	Change  forge.ChangeRequest
	Current *State   // state for the head SHA; nil if firehose has not run on it
	Older   []*State // states of earlier SHAs
}

// ReadStatus reads the recorded state from the bot's comments.
func ReadStatus(ctx context.Context, f forge.Forge, ref forge.ChangeRef) (Status, error) {
	var s Status
	cr, err := f.GetChange(ctx, ref)
	if err != nil {
		return s, err
	}
	self, err := f.Self(ctx)
	if err != nil {
		return s, err
	}
	comments, err := f.ListComments(ctx, ref)
	if err != nil {
		return s, err
	}
	s.Change = cr
	for sha, st := range loadStates(comments, self) {
		if sha == cr.HeadSHA {
			s.Current = st
		} else {
			s.Older = append(s.Older, st)
		}
	}
	sort.Slice(s.Older, func(i, j int) bool { return s.Older[i].SHA < s.Older[j].SHA })
	return s, nil
}
