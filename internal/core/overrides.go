package core

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/kjulin/firehose/internal/forge"
)

// Overrides are per-MR switches set by humans through labels or command
// comments. Every switch can only tighten: it turns something off that the
// policy would otherwise allow. "on" merely removes an earlier "off".
//
// Labels (always honoured, since they only tighten):
//
//	firehose:off  firehose:no-steward  firehose:no-approve  firehose:no-merge
//
// Command comments, one per line, honoured only from users who may push to
// the project:
//
//	/firehose off|on
//	/firehose steward off|on
//	/firehose approve off|on
//	/firehose merge off|on
type Overrides struct {
	Off       bool `json:"everything"`
	NoSteward bool `json:"steward"`
	NoApprove bool `json:"approve"`
	NoMerge   bool `json:"merge"`
}

func (o Overrides) list() []string {
	var out []string
	if o.Off {
		out = append(out, "off")
	}
	if o.NoSteward {
		out = append(out, "steward off")
	}
	if o.NoApprove {
		out = append(out, "approve off")
	}
	if o.NoMerge {
		out = append(out, "merge off")
	}
	return out
}

// parseOverrides fails when the permission of a user who wrote a command
// cannot be read: ignoring the command then could drop an "off" from someone
// who may set it, so the caller has to stop instead of going on without it.
func parseOverrides(ctx context.Context, f forge.Forge, cr forge.ChangeRequest, comments []forge.Comment, self string) (Overrides, error) {
	var o Overrides
	var lookupErr error
	perms := map[string]bool{}
	allowed := func(user string) bool {
		if v, ok := perms[user]; ok {
			return v
		}
		p, err := f.PermissionOf(ctx, cr.Ref.Project, user)
		if err != nil && lookupErr == nil {
			lookupErr = fmt.Errorf("could not verify whether %s may set /firehose commands: %w", user, err)
		}
		ok := err == nil && p >= forge.PermWrite
		perms[user] = ok
		return ok
	}
	for _, c := range comments {
		if c.System || c.Author == self || !strings.Contains(c.Body, "/firehose") {
			continue
		}
		for _, line := range strings.Split(c.Body, "\n") {
			fields := strings.Fields(strings.ToLower(line))
			if len(fields) < 2 || fields[0] != "/firehose" {
				continue
			}
			var target *bool
			var val string
			switch {
			case fields[1] == "off" || fields[1] == "on":
				target, val = &o.Off, fields[1]
			case len(fields) < 3:
			case fields[1] == "steward":
				target, val = &o.NoSteward, fields[2]
			case fields[1] == "approve":
				target, val = &o.NoApprove, fields[2]
			case fields[1] == "merge":
				target, val = &o.NoMerge, fields[2]
			}
			if target == nil || (val != "off" && val != "on") || !allowed(c.Author) {
				continue
			}
			*target = val == "off"
		}
	}
	// Labels are applied last: a label cannot be undone by a comment.
	o.Off = o.Off || slices.Contains(cr.Labels, "firehose:off")
	o.NoSteward = o.NoSteward || slices.Contains(cr.Labels, "firehose:no-steward")
	o.NoApprove = o.NoApprove || slices.Contains(cr.Labels, "firehose:no-approve")
	o.NoMerge = o.NoMerge || slices.Contains(cr.Labels, "firehose:no-merge")
	return o, lookupErr
}
