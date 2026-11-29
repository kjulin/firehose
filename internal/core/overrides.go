package core

import "slices"

// Overrides are the switches people set on one merge request, with labels:
//
//	firehose:no-steward  firehose:no-approve  firehose:no-merge
//
// A switch can only tighten: it turns off a part of a run that the policy
// would otherwise allow. Who may set a label is the forge's business.
//
// Whether firehose runs on a merge request at all is not a switch: that is
// the policy's enabled_when.
type Overrides struct {
	NoSteward bool `json:"steward"`
	NoApprove bool `json:"approve"`
	NoMerge   bool `json:"merge"`
}

func switches(labels []string) Overrides {
	return Overrides{
		NoSteward: slices.Contains(labels, "firehose:no-steward"),
		NoApprove: slices.Contains(labels, "firehose:no-approve"),
		NoMerge:   slices.Contains(labels, "firehose:no-merge"),
	}
}
