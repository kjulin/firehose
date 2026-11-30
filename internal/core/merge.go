package core

import (
	"errors"
	"fmt"

	"github.com/kjulin/firehose/internal/config"
	"github.com/kjulin/firehose/internal/forge"
)

// merge ends an iteration on an approved commit: it merges when the tier and
// the people allow it, and otherwise leaves the approval as the result.
//
// It does not read the merge request again: approve did a moment ago, and
// the forge is given the approved commit, so it refuses if someone has
// pushed since.
func (it *iteration) merge() *end {
	ev := it.Events
	var mr mrRec
	var cl classifyRec
	var apr approveRec
	for name, v := range map[string]any{fileMR: &mr, fileClassify: &cl, fileApprove: &apr} {
		if err := it.work.must(name, v); err != nil {
			return it.fail(err)
		}
	}
	if !apr.Approved {
		return it.fail(errors.New("merge reached for a commit that is not approved"))
	}
	_, ceiling := config.EffectiveCeilings(it.policy, it.Operator)
	switch {
	case mr.SwitchedOff.NoMerge:
		ev.Infof("merge", "not merging: merging is switched off for this merge request")
		return &end{result: Approved}
	case !it.policy.WithinCeiling(cl.Tier, ceiling):
		ev.Infof("merge", "not merging: tier %s is above the merge ceiling (%s)", cl.Tier, orDefault(ceiling, "none"))
		return &end{result: Approved}
	case it.observe:
		return &end{result: Merged}
	}
	switch err := it.Forge.Merge(it.ctx, it.ref, it.head); {
	case err == nil:
		ev.Infof("merge", "merged %s (tier %s within merge ceiling %s)", short(it.head), cl.Tier, ceiling)
		return &end{result: Merged}
	case errors.Is(err, forge.ErrSHAMismatch):
		// The approval is already on the merge request and cannot be
		// withdrawn here, so this is not a clean Superseded.
		ev.Infof("merge", "approved but not merged: %v", err)
		return it.needsPerson(fmt.Sprintf("approved %s, then the head moved before the merge; the approval is still on the merge request", short(it.head)))
	default:
		ev.Infof("merge", "approved but not merged: %v", err)
		return &end{result: Approved, reason: "merge failed: " + oneLine(err.Error())}
	}
}
