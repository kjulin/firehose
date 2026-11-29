// Package render builds the text of the comments firehose posts on a merge
// request. It decides only how they look: what is said in the first lines and
// what is folded away. It knows nothing about firehose's state or its hidden
// markers; the caller appends those and guards the text.
//
// The rule for every comment is the same. The part a person sees without
// clicking is a few lines: what happened, why, and what is needed from them.
// Everything else is in collapsed sections.
package render

import (
	"fmt"
	"regexp"
	"strings"
)

// Rule is one classifier rule that fired.
type Rule struct {
	ID, Tier, Reason string
}

// Status is what the status comment of one commit shows.
type Status struct {
	SHA        string // short form
	Superseded bool   // a newer commit exists; the whole comment is folded
	Result     string // empty while the iteration runs
	Observe    bool   // Result is what would have happened
	Reason     string // one line

	Tier        string
	Rules       []Rule
	AgentTier   string   // tier the classifier agent raised to, with its reasons
	AgentReason []string // empty when the agent pass changed nothing

	PolicySummary  string // empty unless the merge request changes the policy
	PolicyFailed   bool   // the check did not pass; it may have no failure list
	PolicyFailures []string

	Reviewed      bool
	ReviewCount   string   // e.g. "3 findings (1 major, 2 minor)"
	ReviewSummary string   // the reviewer's own summary
	Unposted      []string // findings that were not posted as threads, one line each

	StewardMove    string // empty when the steward has not run
	StewardPushed  string // short SHA of the pushed fix
	StewardSummary string // the steward's full text, markdown

	ApproverVerdict string // empty when the approver has not run
	ApproverReasons []string
}

// StatusComment renders the status comment. The visible part is the heading
// with the result, the reason, and one line of facts.
func StatusComment(s Status) string {
	var b strings.Builder
	state := "In progress"
	if s.Result != "" {
		state = s.Result
		if s.Observe {
			state = "observe only, would be " + s.Result
		}
	}
	if s.Superseded {
		fmt.Fprintf(&b, "<details><summary>Firehose · <code>%s</code> · superseded by a newer commit · %s</summary>\n\n", s.SHA, state)
	} else {
		fmt.Fprintf(&b, "### Firehose · `%s` · %s\n\n", s.SHA, state)
	}
	if s.Reason != "" {
		b.WriteString(oneLine(s.Reason) + "\n\n")
	}

	var facts []string
	if s.Tier != "" {
		facts = append(facts, "tier **"+s.Tier+"**")
	}
	if s.Reviewed {
		facts = append(facts, "review: "+s.ReviewCount)
	}
	if s.StewardMove != "" {
		f := "steward: " + s.StewardMove
		if s.StewardPushed != "" {
			f += " (pushed `" + s.StewardPushed + "`)"
		}
		facts = append(facts, f)
	}
	if s.ApproverVerdict != "" {
		facts = append(facts, "approver: "+s.ApproverVerdict)
	}
	if len(facts) > 0 {
		b.WriteString(strings.Join(facts, " · ") + "\n\n")
	}
	// A failing policy check blocks approval, so it is not folded away.
	failed := s.PolicyFailed || len(s.PolicyFailures) > 0
	if failed {
		fmt.Fprintf(&b, "**Policy change:** %s\n\n", oneLine(s.PolicySummary))
		if len(s.PolicyFailures) > 0 {
			b.WriteString(bullets(s.PolicyFailures) + "\n\n")
		}
	}

	if s.Tier != "" {
		var body strings.Builder
		for _, r := range s.Rules {
			fmt.Fprintf(&body, "- rule `%s` → %s", r.ID, r.Tier)
			if r.Reason != "" {
				fmt.Fprintf(&body, ": %s", oneLine(r.Reason))
			}
			body.WriteString("\n")
		}
		if len(s.AgentReason) > 0 {
			fmt.Fprintf(&body, "- agent pass → %s: %s\n", s.AgentTier, oneLine(strings.Join(s.AgentReason, "; ")))
		}
		if s.PolicySummary != "" && !failed {
			fmt.Fprintf(&body, "\nPolicy change: %s\n", oneLine(s.PolicySummary))
		}
		fold(&b, "Why tier "+s.Tier, body.String())
	}
	if s.Reviewed {
		body := strings.TrimSpace(s.ReviewSummary)
		if len(s.Unposted) > 0 {
			body += "\n\nFindings not posted as threads:\n\n" + bullets(s.Unposted)
		}
		fold(&b, "Review", body)
	}
	if s.StewardMove != "" {
		fold(&b, "Steward", s.StewardSummary)
	}
	if s.ApproverVerdict != "" {
		fold(&b, "Approver", bullets(s.ApproverReasons))
	}
	if s.Superseded {
		b.WriteString("</details>\n\n")
	}
	return b.String()
}

// Escalation is what the comment that asks for a person shows.
type Escalation struct {
	SHA      string   // short form
	Headline string   // one line: what is needed, or why firehose stopped
	Detail   string   // the full reason, markdown; folded when it says more than the headline
	Mention  []string // usernames
	Quiet    bool     // name the users without notifying them
}

// EscalationComment renders the comment that asks for a person.
func EscalationComment(e Escalation) string {
	var b strings.Builder
	fmt.Fprintf(&b, "**Firehose needs a human on `%s`**\n\n", e.SHA)
	head, detail := oneLine(e.Headline), strings.TrimSpace(e.Detail)
	if head == "" {
		head, detail = oneLine(detail), ""
	}
	b.WriteString(head + "\n\n")
	// A detail that only repeats the headline is not worth a click.
	if detail != "" && plain(detail) != plain(head) {
		fold(&b, "Details", detail)
	}
	for _, u := range e.Mention {
		if e.Quiet {
			fmt.Fprintf(&b, "`%s` ", u)
		} else {
			fmt.Fprintf(&b, "@%s ", u)
		}
	}
	return strings.TrimRight(b.String(), " \n") + "\n"
}

// fold writes a collapsed section. An empty body writes nothing. The blank
// lines around the body are needed for markdown inside it to be rendered.
func fold(b *strings.Builder, title, body string) {
	body = strings.TrimSpace(body)
	if body == "" {
		return
	}
	// Text from an agent must not be able to close the section early, nor to
	// open one that it leaves unclosed.
	body = closeFence(sectionTag.ReplaceAllString(body, "&lt;${1}"))
	fmt.Fprintf(b, "<details><summary>%s</summary>\n\n%s\n\n</details>\n\n", title, body)
}

// sectionTag matches the start of a details or summary tag, opening or
// closing, in any case and with the white space HTML allows.
var sectionTag = regexp.MustCompile(`(?i)<(/?\s*(?:details|summary)\b)`)

// fence matches a line that opens or closes a fenced code block.
var fence = regexp.MustCompile("^( {0,3})(`{3,}|~{3,})(.*)$")

// closeFence closes a fenced code block that body leaves open. Inside an open
// fence the closing tag of the section would be shown as code, and every
// section after it would be swallowed.
func closeFence(body string) string {
	open := ""   // the run of backticks or tildes that opened the current block
	indent := "" // the indentation of that run
	for _, l := range strings.Split(body, "\n") {
		m := fence.FindStringSubmatch(l)
		switch {
		case m == nil:
		case open == "":
			// A backtick fence cannot have a backtick after it: such a line
			// is inline code.
			if m[2][0] == '`' && strings.Contains(m[3], "`") {
				continue
			}
			indent, open = m[1], m[2]
		case m[2][0] == open[0] && len(m[2]) >= len(open) && strings.TrimSpace(m[3]) == "":
			open = ""
		}
	}
	if open == "" {
		return body
	}
	// With the indentation of the opener, so that the closer of a block in a
	// list item stays in that item and does not open a block after it.
	return body + "\n" + indent + open
}

func bullets(items []string) string {
	var b strings.Builder
	for _, it := range items {
		fmt.Fprintf(&b, "- %s\n", oneLine(it))
	}
	return strings.TrimRight(b.String(), "\n")
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// plain reduces text to its words, for comparing a headline with its detail.
func plain(s string) string {
	return oneLine(strings.NewReplacer("*", "", "`", "", "#", "", ">", "").Replace(s))
}
