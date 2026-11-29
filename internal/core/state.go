package core

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/kjulin/firehose/internal/forge"
	"github.com/kjulin/firehose/internal/render"
)

// The MR is the database. Each head SHA has one status comment, authored by the
// bot identity, that carries the state for that SHA in a hidden marker:
//
//	<!-- firehose:v1:status:<sha> {json} -->
//
// Only comments authored by the bot identity are ever read as state.

const (
	markerPrefix  = "firehose:v1:"
	statusPrefix  = markerPrefix + "status:"
	findingPrefix = markerPrefix + "finding:"
	escalatePfx   = markerPrefix + "escalation:"
)

func statusKey(sha string) string     { return statusPrefix + sha }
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

type Review struct {
	Summary  string          `json:"summary,omitempty"`
	Findings []forge.Finding `json:"findings"`
}

type StewardRec struct {
	Move    string `json:"move"`
	Summary string `json:"summary,omitempty"`
	Pushed  string `json:"pushed,omitempty"` // new SHA when a fix was pushed
}

type ApproverRec struct {
	Verdict string   `json:"verdict"`
	Reasons []string `json:"reasons,omitempty"`
	Fixable bool     `json:"fixable,omitempty"`
}

// State is everything firehose remembers about one head SHA.
type State struct {
	V          int          `json:"v"`
	SHA        string       `json:"sha"`
	Tier       string       `json:"tier,omitempty"`
	Rules      []RuleHit    `json:"rules,omitempty"`
	AgentPass  *AgentPass   `json:"agent_pass,omitempty"`
	Policy     *PolicyCheck `json:"policy_check,omitempty"`
	Review     *Review      `json:"review,omitempty"`
	Base       string       `json:"base,omitempty"`      // merge base the review was made against
	Truncated  bool         `json:"truncated,omitempty"` // the review saw a truncated diff.patch
	Steward    *StewardRec  `json:"steward,omitempty"`
	Approver   *ApproverRec `json:"approver,omitempty"`
	Result     Result       `json:"result,omitempty"`
	Reason     string       `json:"reason,omitempty"`
	Observe    bool         `json:"observe,omitempty"`
	CostUSD    float64      `json:"cost_usd,omitempty"`
	Superseded bool         `json:"superseded,omitempty"`
	Input      string       `json:"input,omitempty"` // hash of what the finished run saw; see due.go
	CI         string       `json:"ci,omitempty"`    // CI state the run ended with; empty if it never looked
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

// render produces the status comment for a SHA: the text for people, built by
// package render, followed by the hidden state.
func (s *State) render() string {
	v := render.Status{
		SHA: short(s.SHA), Superseded: s.Superseded, Result: string(s.Result), Observe: s.Observe, Reason: s.Reason,
		Tier: s.Tier,
	}
	for _, r := range s.Rules {
		v.Rules = append(v.Rules, render.Rule{ID: r.ID, Tier: r.Tier, Reason: r.Reason})
	}
	if s.AgentPass != nil {
		v.AgentTier, v.AgentReason = s.AgentPass.Tier, s.AgentPass.Reasons
	}
	if s.Policy != nil {
		v.PolicySummary, v.PolicyFailed, v.PolicyFailures = s.Policy.Summary, !s.Policy.OK, s.Policy.Failures
	}
	if s.Review != nil {
		v.Reviewed, v.ReviewCount, v.ReviewSummary = true, countBySeverity(s.Review.Findings), s.Review.Summary
		if len(s.Review.Findings) > maxDiscussionFindings {
			for _, f := range sortedFindings(s.Review.Findings)[maxDiscussionFindings:] {
				v.Unposted = append(v.Unposted, fmt.Sprintf("**%s** `%s:%d` %s", f.Severity, f.File, f.Line, f.Title))
			}
		}
	}
	if s.Steward != nil {
		v.StewardMove, v.StewardPushed, v.StewardSummary = s.Steward.Move, short(s.Steward.Pushed), s.Steward.Summary
	}
	if s.Approver != nil {
		v.ApproverVerdict, v.ApproverReasons = s.Approver.Verdict, s.Approver.Reasons
	}
	// Agent-written text must not be able to open an HTML comment.
	return strings.ReplaceAll(render.StatusComment(v), "<!--", "&lt;!--") + s.marker()
}

const maxDiscussionFindings = 10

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
