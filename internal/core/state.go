package core

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/kjulin/firehose/internal/forge"
)

// The MR is the database. Each head SHA has one status comment, authored by the
// bot identity, that carries the state for that SHA in a hidden marker:
//
//	<!-- firehose:v1:status:<sha> {json} -->
//
// Only comments authored by the bot identity are ever read as state.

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

// State is what firehose remembers about one head SHA: how the last run on
// it ended, and what that run saw (see due.go). What the run concluded is in
// the comment itself, for people.
type State struct {
	V       int    `json:"v"`
	SHA     string `json:"sha"`
	Result  Result `json:"result,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Observe bool   `json:"observe,omitempty"`
	Input   string `json:"input,omitempty"` // hash of what the finished run saw
	CI      string `json:"ci,omitempty"`    // CI result the run ended with; empty if CI was still running
}

// loadStates returns the state of every SHA recorded on the MR by self.
func loadStates(comments []forge.Comment, self string) map[string]*State {
	out := map[string]*State{}
	for _, c := range comments {
		if c.Author != self || self == "" {
			continue
		}
		st, ok := parseMarker(c.Body)
		if !ok {
			continue
		}
		out[st.SHA] = st
	}
	return out
}

func parseMarker(body string) (*State, bool) {
	// The real marker is always the last thing in the comment. Taking the last
	// occurrence means text an agent wrote earlier in the body cannot pose as it.
	i := strings.LastIndex(body, "<!-- "+statusPrefix)
	if i < 0 {
		return nil, false
	}
	rest := body[i+len("<!-- "+statusPrefix):]
	end := strings.Index(rest, " -->")
	if end < 0 {
		return nil, false
	}
	rest = rest[:end]
	sp := strings.IndexByte(rest, ' ')
	if sp < 0 {
		return nil, false
	}
	var st State
	if err := json.Unmarshal([]byte(rest[sp+1:]), &st); err != nil {
		return nil, false
	}
	if st.SHA != rest[:sp] || st.V != 1 {
		return nil, false
	}
	return &st, true
}

// marker renders the hidden state. json.Marshal escapes '<' and '>', so the
// payload can never terminate the HTML comment.
func (s *State) marker() string {
	b, _ := json.Marshal(s)
	return fmt.Sprintf("<!-- %s%s %s -->", statusPrefix, s.SHA, b)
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
