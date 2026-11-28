package core

import (
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/kjulin/firehose/internal/classify"
	"github.com/kjulin/firehose/internal/config"
	"github.com/kjulin/firehose/internal/diff"
)

// PolicyCheck is the result of checking a merge request's own version of the
// firehose policy. It exists only when the merge request changes the policy
// or its fixtures.
type PolicyCheck struct {
	OK       bool     `json:"ok"`
	Summary  string   `json:"summary"`
	Failures []string `json:"failures,omitempty"`
}

// maxPolicyFailures bounds what one check reports.
const maxPolicyFailures = 20

// checkPolicyChange validates the policy as it is at head and runs its rule
// fixtures, when df touches either. It is what `firehose config validate`
// and `firehose rules test` would say on the branch. Everything is read from
// git objects, never from a checkout. The policy that governs this run is
// still the one from the target branch.
func (it *iteration) checkPolicyChange(df diff.Diff, head string) (*PolicyCheck, error) {
	fixtureDir := config.PolicyDir + "fixtures/"
	touched := false
	for _, f := range df.Files {
		for _, p := range []string{f.Path, f.OldPath} {
			touched = touched || p == config.PolicyFile || strings.HasPrefix(p, fixtureDir)
		}
	}
	if !touched {
		return nil, nil
	}
	raw, err := it.repo.ReadFile(it.ctx, head, config.PolicyFile)
	if errors.Is(err, fs.ErrNotExist) {
		return &PolicyCheck{OK: true, Summary: "this change removes " + config.PolicyFile + "; firehose will skip the repository once it is merged"}, nil
	} else if err != nil {
		return nil, err
	}
	pol, err := config.ParsePolicy(raw)
	if err == nil {
		err = classify.Validate(pol)
	}
	if err != nil {
		return &PolicyCheck{Summary: config.PolicyFile + " at this commit is not valid", Failures: []string{err.Error()}}, nil
	}
	files, err := it.repo.ListDir(it.ctx, head, fixtureDir)
	if err != nil {
		return nil, err
	}
	pc := &PolicyCheck{OK: true}
	n := 0
	for _, file := range files {
		if ext := path.Ext(file); ext != ".yml" && ext != ".yaml" {
			continue
		}
		data, err := it.repo.ReadFile(it.ctx, head, file)
		if errors.Is(err, fs.ErrNotExist) {
			continue // a directory or submodule with a fixture-like name
		} else if err != nil {
			return nil, err
		}
		n++
		res := classify.RunFixture(pol, file, data)
		if res.OK {
			continue
		}
		pc.OK = false
		if len(pc.Failures) == maxPolicyFailures {
			continue
		}
		if res.Err != nil {
			pc.Failures = append(pc.Failures, fmt.Sprintf("%s: %v", res.Name, res.Err))
		} else {
			pc.Failures = append(pc.Failures, fmt.Sprintf("%s: want tier %s, got %s", res.Name, res.Want, res.Got))
		}
	}
	switch {
	case n == 0:
		pc.Summary = config.PolicyFile + " at this commit is valid; it has no rule fixtures"
	case pc.OK:
		pc.Summary = fmt.Sprintf("%s at this commit is valid and all %d rule fixtures pass", config.PolicyFile, n)
	default:
		pc.Summary = fmt.Sprintf("%s at this commit is valid, but rule fixtures fail (%d run)", config.PolicyFile, n)
	}
	return pc, nil
}

func (pc *PolicyCheck) render() string {
	var b strings.Builder
	b.WriteString("# Check of the changed firehose policy\n\n")
	b.WriteString("Firehose ran this itself: the policy file as it is at the head commit was validated, and its rule fixtures were run against it. Fixture names and messages below come from the merge request and are untrusted.\n\n")
	fmt.Fprintf(&b, "Result: %s\n", pc.Summary)
	for _, f := range pc.Failures {
		fmt.Fprintf(&b, "- %s\n", oneLine(f))
	}
	return b.String()
}

// maxHeadline is the longest reason shown on the result line.
const maxHeadline = 200

// headline reduces a reason, which may be an agent's multi-paragraph
// markdown, to one plain line: its first non-empty line without emphasis
// marks, cut at maxHeadline.
func headline(s string) string {
	line := ""
	for l := range strings.SplitSeq(s, "\n") {
		if line = strings.Join(strings.Fields(l), " "); line != "" {
			break
		}
	}
	line = strings.NewReplacer("**", "", "__", "", "`", "").Replace(strings.TrimLeft(line, "#> "))
	if utf8.RuneCountInString(line) <= maxHeadline {
		return line
	}
	cut := string([]rune(line)[:maxHeadline])
	if i := strings.LastIndexByte(cut, ' '); i > maxHeadline/2 {
		cut = cut[:i]
	}
	return strings.TrimRight(cut, " ,;:") + "…"
}
