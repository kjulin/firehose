package core

import (
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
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

// Limits of one policy check. What it reads and evaluates comes from the
// merge request, so all of it is bounded. Hitting a limit fails the check; it
// is never an error of the run.
const (
	maxPolicyFailures = 20      // failures reported
	maxFailureLen     = 300     // runes per failure
	maxPolicyBytes    = 1 << 20 // size of the policy file and of each fixture
	maxFixtures       = 200     // fixtures run
	policyCheckTime   = 30 * time.Second
)

// checkPolicyChange validates the policy as it is at head and runs its rule
// fixtures, when df touches either. It is what `firehose config validate`
// and `firehose rules test` would say on the branch. Everything is read from
// git objects, never from a checkout. The policy that governs this run is
// still the one from the target branch.
func (it *iteration) checkPolicyChange(df diff.Diff, head string) (*PolicyCheck, error) {
	fixtureDir := config.PolicyDir + "fixtures/"
	touched, removed := false, false
	for _, f := range df.Files {
		for _, p := range []string{f.Path, f.OldPath} {
			touched = touched || p == config.PolicyFile || strings.HasPrefix(p, fixtureDir)
		}
		removed = removed || f.Path == config.PolicyFile && f.Status == "D" || f.OldPath == config.PolicyFile && f.Path != config.PolicyFile
	}
	if !touched {
		return nil, nil
	}
	fail := func(summary string, failures ...string) *PolicyCheck {
		pc := &PolicyCheck{Summary: summary}
		for _, f := range failures {
			pc.Failures = append(pc.Failures, clip(oneLine(f), maxFailureLen))
		}
		return pc
	}

	// Which policy the fixtures are run against.
	pol, what := it.policy, "the policy in force"
	raw, err := it.repo.ReadFile(it.ctx, head, config.PolicyFile)
	switch {
	case errors.Is(err, fs.ErrNotExist) && removed:
		return &PolicyCheck{OK: true, Summary: "this change removes " + config.PolicyFile + "; firehose will skip the repository once it is merged"}, nil
	case errors.Is(err, fs.ErrNotExist):
		// Only fixtures changed, on a branch without the policy file: they
		// will meet the policy in force once merged.
	case err != nil:
		return nil, err
	case len(raw) > maxPolicyBytes:
		return fail(fmt.Sprintf("%s at this commit is larger than %d bytes and was not checked", config.PolicyFile, maxPolicyBytes)), nil
	default:
		what = config.PolicyFile + " at this commit"
		if pol, err = config.ParsePolicy(raw); err == nil {
			err = classify.Validate(pol)
		}
		if err != nil {
			return fail(what+" is not valid", err.Error()), nil
		}
	}

	files, err := it.repo.ListDir(it.ctx, head, fixtureDir)
	if err != nil {
		return nil, err
	}
	files = slices.DeleteFunc(files, func(f string) bool { ext := path.Ext(f); return ext != ".yml" && ext != ".yaml" })
	if len(files) > maxFixtures {
		return fail(fmt.Sprintf("%s has %d rule fixtures, more than the %d firehose runs; none were run", fixtureDir, len(files), maxFixtures)), nil
	}
	pc := &PolicyCheck{OK: true}
	add := func(msg string) {
		pc.OK = false
		if len(pc.Failures) < maxPolicyFailures {
			pc.Failures = append(pc.Failures, clip(oneLine(msg), maxFailureLen))
		}
	}
	deadline := time.Now().Add(policyCheckTime)
	for i, file := range files {
		if time.Now().After(deadline) {
			add(fmt.Sprintf("stopped after %s with %d of %d fixtures run", policyCheckTime, i, len(files)))
			break
		}
		data, err := it.repo.ReadFile(it.ctx, head, file)
		if err != nil {
			return nil, err
		}
		if len(data) > maxPolicyBytes {
			add(fmt.Sprintf("%s: larger than %d bytes, not run", path.Base(file), maxPolicyBytes))
			continue
		}
		if res := classify.RunFixture(pol, file, data); res.Err != nil {
			add(fmt.Sprintf("%s: %v", res.Name, res.Err))
		} else if !res.OK {
			add(fmt.Sprintf("%s: want tier %s, got %s", res.Name, res.Want, res.Got))
		}
	}
	switch {
	case len(files) == 0:
		pc.Summary = what + " is valid; there are no rule fixtures"
	case pc.OK:
		pc.Summary = fmt.Sprintf("%s is valid and all %d rule fixtures pass", what, len(files))
	default:
		pc.Summary = fmt.Sprintf("rule fixtures fail against %s (%d fixtures)", what, len(files))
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

// bold matches a markdown bold span. What is a mark is decided by the
// characters inside the span, not around it: the text starts right after the
// opening mark and ends right before the closing one, or in a /** glob that
// the closing mark follows directly. A ** next to a slash
// or a star is part of a glob such as dir/** or **/x, not a mark; so is one
// directly after a word character. The closing mark may not be followed by a
// slash or a star either, as in a quoted `**/x` inside a span; RE2 has no
// lookahead, so the match takes that character and headline puts it back and
// repeats. code matches a code span. Underscores are left alone: they are far
// more often part of a file name.
var (
	bold = regexp.MustCompile(`(^|[^/*\w])\*\*([^\s/*](?:.*?(?:[^\s/*]|/\*\*))??)\*\*($|[^/*])`)
	code = regexp.MustCompile("`([^`]+)`")
)

// headline reduces a reason, which may be an agent's multi-paragraph
// markdown, to one plain line: its first line that has text once heading,
// quote and emphasis marks are removed, cut at maxHeadline.
func headline(s string) string {
	for l := range strings.SplitSeq(s, "\n") {
		l = strings.TrimLeft(strings.Join(strings.Fields(l), " "), "#> ")
		// Repeat: the character taken after one span may open the next.
		for {
			n := bold.ReplaceAllString(l, "$1$2$3")
			if n == l {
				break
			}
			l = n
		}
		l = strings.TrimSpace(code.ReplaceAllString(l, "$1"))
		if strings.ContainsFunc(l, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) {
			return clip(l, maxHeadline)
		}
	}
	return ""
}

// clip cuts s to at most max runes, at a word boundary where one is near, and
// marks the cut.
func clip(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	cut := string([]rune(s)[:max])
	if i := strings.LastIndexByte(cut, ' '); i > len(cut)/2 {
		cut = cut[:i]
	}
	return strings.TrimRight(cut, " ,;:") + "…"
}
