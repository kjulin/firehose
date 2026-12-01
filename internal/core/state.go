package core

import (
	"fmt"
	"sort"
	"strings"

	"github.com/kjulin/firehose/internal/forge"
)

// Each comment firehose writes ends with a hidden marker that names it:
//
//	<!-- firehose:v1:status:<sha> -->
//
// The marker is how firehose finds its own comment to update it, and nothing
// more: a run reads nothing back from what an earlier run wrote.

const (
	markerPrefix = "firehose:v1:"
	statusPrefix = markerPrefix + "status:"
	reviewPrefix = markerPrefix + "review:"
	escalatePfx  = markerPrefix + "escalation:"
)

func statusKey(sha string) string     { return statusPrefix + sha }
func reviewKey(sha string) string     { return reviewPrefix + sha }
func escalationKey(sha string) string { return escalatePfx + sha }

// RuleHit is one fired classifier rule.
type RuleHit struct {
	ID     string `json:"id"`
	Tier   string `json:"tier"`
	Reason string `json:"reason,omitempty"`
}

type AgentPass struct {
	Tier    string   `json:"tier"`
	Reasons []string `json:"reasons,omitempty"`
}

func short(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}

var severityRank = map[string]int{"critical": 0, "major": 1, "minor": 2, "nit": 3}

func sortedFindings(in []forge.Finding) []forge.Finding {
	out := append([]forge.Finding(nil), in...)
	sort.SliceStable(out, func(i, j int) bool {
		ri, iok := severityRank[out[i].Severity]
		rj, jok := severityRank[out[j].Severity]
		if !iok {
			ri = 9
		}
		if !jok {
			rj = 9
		}
		return ri < rj
	})
	return out
}

func countBySeverity(fs []forge.Finding) string {
	if len(fs) == 0 {
		return "no findings"
	}
	n := map[string]int{}
	for _, f := range fs {
		n[f.Severity]++
	}
	var parts []string
	for _, sev := range []string{"critical", "major", "minor", "nit"} {
		if n[sev] > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n[sev], sev))
		}
	}
	noun := "findings"
	if len(fs) == 1 {
		noun = "finding"
	}
	return fmt.Sprintf("%d %s (%s)", len(fs), noun, strings.Join(parts, ", "))
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// stripMarkers removes hidden firehose markers from a comment body, for the
// comment history shown to agents.
func stripMarkers(body string) string {
	for {
		i := strings.Index(body, "<!-- "+markerPrefix)
		if i < 0 {
			return strings.TrimSpace(body)
		}
		end := strings.Index(body[i:], "-->")
		if end < 0 {
			return strings.TrimSpace(body[:i])
		}
		body = body[:i] + body[i+end+3:]
	}
}
