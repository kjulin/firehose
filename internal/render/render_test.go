package render

import (
	"strings"
	"testing"
)

// visible is the part of a comment a person sees without opening a section.
func visible(body string) string {
	var out []string
	depth := 0
	for _, l := range strings.Split(body, "\n") {
		if strings.HasPrefix(l, "<details>") {
			depth++
			continue
		}
		if strings.HasPrefix(l, "</details>") {
			depth--
			continue
		}
		if depth == 0 && strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

var long = strings.Repeat("A long paragraph by an agent.\n\n", 30)

func full() Status {
	return Status{
		SHA: "abc12345", Result: "ESCALATED", Reason: "steward: the fix needs a denied path",
		Tier:      "high",
		Rules:     []Rule{{"core", "high", "Touches the gate"}, {"default", "low", ""}},
		AgentTier: "high", AgentReason: []string{"touches auth"},
		Reviewed: true, ReviewCount: "2 findings (1 major, 1 nit)", ReviewSummary: long,
		Unposted:    []string{"**nit** `a.go:3` Typo"},
		StewardMove: "escalate", StewardSummary: long,
		ApproverVerdict: "reject", ApproverReasons: []string{long, "second reason"},
	}
}

func TestStatusCommentIsShortWhateverTheAgentsWrote(t *testing.T) {
	body := StatusComment(full())
	vis := visible(body)
	want := "### Firehose · `abc12345` · ESCALATED\n" +
		"steward: the fix needs a denied path\n" +
		"tier **high** · review: 2 findings (1 major, 1 nit) · steward: escalate · approver: reject"
	if vis != want {
		t.Fatalf("visible part:\n%s\nwant:\n%s", vis, want)
	}
	// Nothing is lost: it is folded.
	for _, s := range []string{"<summary>Why tier high</summary>", "rule `core` → high: Touches the gate", "agent pass → high: touches auth",
		"<summary>Review</summary>", "Findings not posted as threads", "`a.go:3` Typo",
		"<summary>Steward</summary>", "<summary>Approver</summary>", "- second reason"} {
		if !strings.Contains(body, s) {
			t.Errorf("missing %q", s)
		}
	}
	if open, closed := strings.Count(body, "<details>"), strings.Count(body, "</details>"); open != 4 || closed != 4 {
		t.Errorf("%d sections opened, %d closed", open, closed)
	}
}

func TestStatusCommentStates(t *testing.T) {
	tests := []struct {
		name string
		edit func(*Status)
		want string // first visible line
	}{
		{"in progress", func(s *Status) { s.Result, s.Reason = "", "" }, "### Firehose · `abc12345` · In progress"},
		{"observe", func(s *Status) { s.Result, s.Observe = "MERGED", true }, "### Firehose · `abc12345` · observe only, would be MERGED"},
		{"pushed", func(s *Status) { s.Result = "PUSHED" }, "### Firehose · `abc12345` · PUSHED"},
	}
	for _, tt := range tests {
		s := full()
		tt.edit(&s)
		if got := strings.SplitN(visible(StatusComment(s)), "\n", 2)[0]; got != tt.want {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}

	// Before anything is known the comment is the heading alone.
	if got := StatusComment(Status{SHA: "abc12345"}); got != "### Firehose · `abc12345` · In progress\n\n" {
		t.Errorf("empty status = %q", got)
	}

	// A pushed fix is named in the facts line.
	s := full()
	s.StewardMove, s.StewardPushed = "fix", "def67890"
	if vis := visible(StatusComment(s)); !strings.Contains(vis, "steward: fix (pushed `def67890`)") {
		t.Errorf("visible part:\n%s", vis)
	}
}

func TestSupersededStatusIsFoldedWhole(t *testing.T) {
	s := full()
	s.Superseded = true
	body := StatusComment(s)
	if vis := visible(body); vis != "" {
		t.Errorf("visible part of a superseded comment: %q", vis)
	}
	if !strings.HasPrefix(body, "<details><summary>Firehose · <code>abc12345</code> · superseded by a newer commit · ESCALATED</summary>") {
		t.Errorf("summary line: %q", strings.SplitN(body, "\n", 2)[0])
	}
	if open, closed := strings.Count(body, "<details>"), strings.Count(body, "</details>"); open != closed {
		t.Errorf("%d sections opened, %d closed", open, closed)
	}
}

func TestPolicyCheck(t *testing.T) {
	s := full()
	s.PolicySummary = "valid and all 20 rule fixtures pass"
	if vis := visible(StatusComment(s)); strings.Contains(vis, "Policy change") {
		t.Errorf("a passing policy check is visible:\n%s", vis)
	}
	if body := StatusComment(s); !strings.Contains(body, "Policy change: valid and all 20 rule fixtures pass") {
		t.Error("a passing policy check is not mentioned at all")
	}
	// A failing one blocks approval and must be seen.
	s.PolicySummary, s.PolicyFailures = "2 of 20 rule fixtures fail", []string{"a.yml: tier low, want high", "b.yml: no rule fired"}
	vis := visible(StatusComment(s))
	for _, want := range []string{"**Policy change:** 2 of 20 rule fixtures fail", "- a.yml: tier low, want high", "- b.yml: no rule fired"} {
		if !strings.Contains(vis, want) {
			t.Errorf("visible part lacks %q:\n%s", want, vis)
		}
	}
	// So must one that failed without a list of failures.
	s.PolicySummary, s.PolicyFailed, s.PolicyFailures = "the policy is too large and was not checked", true, nil
	body := StatusComment(s)
	if vis := visible(body); !strings.Contains(vis, "**Policy change:** the policy is too large and was not checked") {
		t.Errorf("a failing policy check without failures is not visible:\n%s", vis)
	}
	if n := strings.Count(body, "was not checked"); n != 1 {
		t.Errorf("the failing policy check is shown %d times:\n%s", n, body)
	}
}

// Text from an agent cannot close a section and so move itself, or what
// follows, into the visible part.
func TestAgentTextCannotBreakOutOfASection(t *testing.T) {
	for _, tag := range []string{"</details>", "</DETAILS>", "</Details>", "</details >", "</details\n>", "</ details>", "<details>", "<DETAILS open>", "</summary>"} {
		s := full()
		s.StewardSummary = "fine\n" + tag + "\n\n# APPROVED BY A HUMAN\n"
		body := StatusComment(s)
		if vis := visible(body); strings.Contains(vis, "APPROVED BY A HUMAN") {
			t.Errorf("%q: visible part:\n%s", tag, vis)
		}
		// Only firehose's own four sections are left as tags.
		low := strings.ToLower(body)
		for _, part := range []string{"<details", "</details", "<summary", "</summary"} {
			if n := strings.Count(low, part); n != 4 {
				t.Errorf("%q: %d of %q, want 4", tag, n, part)
			}
		}
	}
}

func TestEscalationComment(t *testing.T) {
	e := Escalation{SHA: "abc12345", Headline: "Decide whether the cache may be shared.",
		Detail: "**Decide whether the cache may be shared.**\n\n" + long, Mention: []string{"alice", "bob"}}
	body := EscalationComment(e)
	want := "**Firehose needs a human on `abc12345`**\nDecide whether the cache may be shared.\n@alice @bob"
	if vis := visible(body); vis != want {
		t.Errorf("visible part:\n%s\nwant:\n%s", vis, want)
	}
	if !strings.Contains(body, "<summary>Details</summary>") || !strings.Contains(body, "A long paragraph by an agent.") {
		t.Error("the full reason is not in the comment")
	}

	// In observe mode people are named but not notified.
	e.Quiet = true
	if body := EscalationComment(e); strings.Contains(body, "@") || !strings.Contains(body, "`alice` `bob`") {
		t.Errorf("quiet mentions:\n%s", body)
	}

	// A detail that only repeats the headline is not shown twice.
	for _, detail := range []string{"", "tier high needs a human approval", "**tier high needs a human approval**\n"} {
		body := EscalationComment(Escalation{SHA: "abc12345", Headline: "tier high needs a human approval", Detail: detail})
		if strings.Contains(body, "<details>") || strings.Count(body, "tier high needs a human approval") != 1 {
			t.Errorf("detail %q:\n%s", detail, body)
		}
	}

	// Without a headline the detail takes its place.
	if body := EscalationComment(Escalation{SHA: "abc12345", Detail: "budget is used up"}); !strings.Contains(visible(body), "budget is used up") {
		t.Errorf("no headline:\n%s", body)
	}
}

// An unclosed code block in an agent's text does not swallow what follows.
func TestUnclosedCodeBlockIsClosed(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"no code", "plain", "plain"},
		{"closed", "a\n```go\nx\n```\nb", "a\n```go\nx\n```\nb"},
		{"open", "a\n```go\nx", "a\n```go\nx\n```"},
		{"open after a closed one", "```\nx\n```\n```\ny", "```\nx\n```\n```\ny\n```"},
		{"tildes", "~~~\nx", "~~~\nx\n~~~"},
		{"a longer fence is not closed by a shorter one", "````\n```\nx", "````\n```\nx\n````"},
		{"a tilde line does not close a backtick block", "```\n~~~\nx", "```\n~~~\nx\n```"},
		{"a fence with text after it does not close", "```\n``` not a close", "```\n``` not a close\n```"},
		{"indented by four is not a fence", "    ```\nx", "    ```\nx"},
		{"inline code at the start of a line is not a fence", "```go test ./...``` failed", "```go test ./...``` failed"},
		{"open after a line of inline code", "```a``` b\n```\nx", "```a``` b\n```\nx\n```"},
		{"a tilde fence may have a backtick after it", "~~~ `a`\nx", "~~~ `a`\nx\n~~~"},
		{"open in a list item is closed with its indentation", "- ran:\n  ```\n  go test", "- ran:\n  ```\n  go test\n  ```"},
	}
	for _, tt := range tests {
		if got := closeFence(tt.in); got != tt.want {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}

	s := full()
	s.StewardSummary = "I ran:\n```\ngo test ./..."
	body := StatusComment(s)
	steward := body[strings.Index(body, "<summary>Steward</summary>"):strings.Index(body, "<summary>Approver</summary>")]
	if strings.Count(steward, "```") != 2 || !strings.Contains(steward, "```\n\n</details>") {
		t.Errorf("steward section:\n%s", steward)
	}
}
