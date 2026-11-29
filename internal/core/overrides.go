package core

import "slices"

// Overrides are the switches people set on one merge request, with labels:
//
//	firehose:off  firehose:no-steward  firehose:no-approve  firehose:no-merge
//
// A switch can only tighten: it turns something off that the policy would
// otherwise allow. Who may set a label is the forge's business.
type Overrides struct {
	Off       bool `json:"everything"`
	NoSteward bool `json:"steward"`
	NoApprove bool `json:"approve"`
	NoMerge   bool `json:"merge"`
}

func switches(labels []string) Overrides {
	return Overrides{
		Off:       slices.Contains(labels, "firehose:off"),
		NoSteward: slices.Contains(labels, "firehose:no-steward"),
		NoApprove: slices.Contains(labels, "firehose:no-approve"),
		NoMerge:   slices.Contains(labels, "firehose:no-merge"),
	}
}
