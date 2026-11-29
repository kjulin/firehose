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

// render produces the human-readable status comment for a SHA.
func (s *State) render() string {
	var b strings.Builder
	if s.Superseded {
		fmt.Fprintf(&b, "<details><summary>Firehose · <code>%s</code> · superseded by a newer commit</summary>\n\n", short(s.SHA))
	} else {
		fmt.Fprintf(&b, "### Firehose · `%s`\n\n", short(s.SHA))
	}
	if s.Result != "" {
		verb := string(s.Result)
		if s.Observe {
			verb = "observe only, would be " + verb
		}
		fmt.Fprintf(&b, "**Result: %s**", verb)
		if s.Reason != "" {
			fmt.Fprintf(&b, " — %s", oneLine(s.Reason))
		}
		b.WriteString("\n\n")
	} else {
		b.WriteString("**In progress**\n\n")
	}
	if s.Tier != "" {
		fmt.Fprintf(&b, "**Risk tier: %s**\n\n", s.Tier)
		for _, r := range s.Rules {
			fmt.Fprintf(&b, "- rule `%s` → %s", r.ID, r.Tier)
			if r.Reason != "" {
				fmt.Fprintf(&b, ": %s", oneLine(r.Reason))
			}
			b.WriteString("\n")
		}
		if s.AgentPass != nil && len(s.AgentPass.Reasons) > 0 {
			fmt.Fprintf(&b, "- agent pass → %s: %s\n", s.AgentPass.Tier, oneLine(strings.Join(s.AgentPass.Reasons, "; ")))
		}
		b.WriteString("\n")
	}
	if s.Policy != nil {
		fmt.Fprintf(&b, "**Policy change:** %s\n\n", s.Policy.Summary)
		for _, f := range s.Policy.Failures {
			fmt.Fprintf(&b, "- %s\n", oneLine(f))
		}
		if len(s.Policy.Failures) > 0 {
			b.WriteString("\n")
		}
	}
	if s.Review != nil {
		fmt.Fprintf(&b, "**Review:** %s", countBySeverity(s.Review.Findings))
		if s.Review.Summary != "" {
			fmt.Fprintf(&b, " — %s", oneLine(s.Review.Summary))
		}
		b.WriteString("\n\n")
		if len(s.Review.Findings) > maxDiscussionFindings {
			b.WriteString("<details><summary>Findings not posted as threads</summary>\n\n")
			for _, f := range sortedFindings(s.Review.Findings)[maxDiscussionFindings:] {
				fmt.Fprintf(&b, "- **%s** `%s:%d` %s\n", f.Severity, f.File, f.Line, oneLine(f.Title))
			}
			b.WriteString("\n</details>\n\n")
		}
	}
	if s.Steward != nil {
		fmt.Fprintf(&b, "**Steward:** %s", s.Steward.Move)
		if s.Steward.Pushed != "" {
			fmt.Fprintf(&b, " (pushed `%s`)", short(s.Steward.Pushed))
		}
		b.WriteString("\n\n")
		if s.Steward.Summary != "" {
			b.WriteString(quote(s.Steward.Summary) + "\n\n")
		}
	}
	if s.Approver != nil {
		fmt.Fprintf(&b, "**Approver:** %s\n\n", s.Approver.Verdict)
		for _, r := range s.Approver.Reasons {
			fmt.Fprintf(&b, "- %s\n", oneLine(r))
		}
		b.WriteString("\n")
	}
	if s.Superseded {
		b.WriteString("</details>\n\n")
	}
	// Agent-written text must not be able to open an HTML comment.
	return strings.ReplaceAll(b.String(), "<!--", "&lt;!--") + s.marker()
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

func quote(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i, l := range lines {
		lines[i] = "> " + l
	}
	return strings.Join(lines, "\n")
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
