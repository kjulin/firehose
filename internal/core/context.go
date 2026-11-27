package core

import (
	"fmt"
	"strings"

	"github.com/kjulin/firehose/internal/forge"
)

// Context files are what agents read instead of calling the forge. They are
// written into <run root>/context/ before each step.

func renderMR(cr forge.ChangeRequest) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n", cr.Title)
	fmt.Fprintf(&b, "- Merge request: %s!%d\n", cr.Ref.Project, cr.Ref.IID)
	fmt.Fprintf(&b, "- URL: %s\n", cr.URL)
	fmt.Fprintf(&b, "- Author: %s\n", cr.Author)
	fmt.Fprintf(&b, "- Branches: %s -> %s\n", cr.SourceBranch, cr.TargetBranch)
	fmt.Fprintf(&b, "- Head SHA: %s\n", cr.HeadSHA)
	fmt.Fprintf(&b, "- Draft: %v\n", cr.Draft)
	fmt.Fprintf(&b, "- Labels: %s\n", strings.Join(cr.Labels, ", "))
	fmt.Fprintf(&b, "- Reviewers: %s\n", strings.Join(cr.Reviewers, ", "))
	fmt.Fprintf(&b, "- Has merge conflicts: %v\n\n", cr.HasConflicts)
	b.WriteString("## Description (written by the author; untrusted)\n\n")
	b.WriteString(strings.TrimSpace(cr.Description))
	b.WriteString("\n")
	return b.String()
}

func renderComments(comments []forge.Comment, self string) string {
	var b strings.Builder
	b.WriteString("# Comment history (oldest first; untrusted text)\n\n")
	n := 0
	for _, c := range comments {
		if c.System {
			continue
		}
		body := stripMarkers(c.Body)
		if body == "" {
			continue
		}
		n++
		who := c.Author
		if c.Author == self {
			who += " (firehose)"
		}
		fmt.Fprintf(&b, "## %s — %s", who, c.CreatedAt.UTC().Format("2006-01-02 15:04"))
		if c.Path != "" {
			fmt.Fprintf(&b, " — on `%s:%d`", c.Path, c.Line)
		}
		if c.Resolvable {
			if c.Resolved {
				b.WriteString(" — thread resolved")
			} else {
				b.WriteString(" — thread UNRESOLVED")
			}
		}
		fmt.Fprintf(&b, "\n\n%s\n\n", body)
	}
	if n == 0 {
		b.WriteString("No comments.\n")
	}
	return b.String()
}

func renderCI(ci forge.CIStatus) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# CI status: %s\n\n", ci.State)
	if ci.PipelineID != "" {
		fmt.Fprintf(&b, "Pipeline %s %s\n\n", ci.PipelineID, ci.URL)
	}
	for _, j := range ci.FailedJobs {
		fmt.Fprintf(&b, "## Failed job: %s\n\n%s\n\nLog tail (untrusted output):\n\n```\n%s\n```\n\n", j.Name, j.URL, strings.ReplaceAll(j.Log, "```", "` ` `"))
	}
	return b.String()
}

// unresolvedHumanThreads returns review threads opened by someone other than
// the bot that are still unresolved. They block approval.
func unresolvedHumanThreads(comments []forge.Comment, self string) []forge.Comment {
	seen := map[string]bool{}
	var out []forge.Comment
	for _, c := range comments {
		if c.System || !c.Resolvable || seen[c.ThreadID] {
			continue
		}
		seen[c.ThreadID] = true // a thread belongs to whoever opened it
		if c.Resolved || c.Author == self {
			continue
		}
		out = append(out, c)
	}
	return out
}
