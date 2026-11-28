package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/kjulin/firehose/internal/forge"
)

const (
	maxJobLogs  = 5        // failed jobs whose log is fetched
	maxLogLines = 200      // lines kept per log
	maxLogBytes = 20 << 10 // bytes kept per log
)

type checkRun struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Status     string `json:"status"`     // queued | in_progress | completed | waiting | requested | pending
	Conclusion string `json:"conclusion"` // success | failure | neutral | cancelled | skipped | timed_out | action_required | stale | startup_failure
	HTMLURL    string `json:"html_url"`
	App        *struct {
		Slug string `json:"slug"`
	} `json:"app"`
}

// CIStatus combines the check runs and the commit statuses of sha.
//
// Nothing reported is "none". Anything not finished is "running", so a failed
// check only shows once the rest has finished too. Then any failed, cancelled,
// timed out or action-required check, or a failed or errored status, makes it
// red; success, neutral and skipped count as passed.
//
// For red, the failed checks are listed and the first few that are GitHub
// Actions jobs carry the tail of their log.
func (c *Client) CIStatus(ctx context.Context, ref forge.ChangeRef, sha string) (forge.CIStatus, error) {
	commit := repoPath(ref.Project) + "/commits/" + sha
	var runs []checkRun
	err := pages(ctx, c, commit+"/check-runs", nil, func(p struct {
		CheckRuns []checkRun `json:"check_runs"`
	}) {
		runs = append(runs, p.CheckRuns...)
	})
	if err != nil {
		return forge.CIStatus{}, err
	}
	type status struct {
		Context   string `json:"context"`
		State     string `json:"state"` // success | pending | failure | error
		TargetURL string `json:"target_url"`
	}
	var statuses []status
	err = pages(ctx, c, commit+"/status", nil, func(p struct {
		Statuses []status `json:"statuses"`
	}) {
		statuses = append(statuses, p.Statuses...)
	})
	if err != nil {
		return forge.CIStatus{}, err
	}

	st := forge.CIStatus{State: forge.CINone, URL: fmt.Sprintf("%s/%s/pull/%d/checks", c.base, ref.Project, ref.IID)}
	if len(runs)+len(statuses) == 0 {
		return st, nil
	}
	running := false
	var failed []checkRun
	for _, r := range runs {
		switch {
		case r.Status != "completed":
			running = true
		case r.Conclusion != "success" && r.Conclusion != "neutral" && r.Conclusion != "skipped":
			failed = append(failed, r)
		}
	}
	for _, s := range statuses {
		switch s.State {
		case "pending":
			running = true
		case "failure", "error":
			failed = append(failed, checkRun{Name: s.Context, HTMLURL: s.TargetURL})
		}
	}
	switch {
	case running:
		st.State = forge.CIRunning
	case len(failed) == 0:
		st.State = forge.CIGreen
	default:
		st.State = forge.CIRed
		for _, r := range failed {
			fj := forge.FailedJob{Name: r.Name, URL: r.HTMLURL}
			if r.App != nil && r.App.Slug == "github-actions" && r.ID != 0 && len(st.FailedJobs) < maxJobLogs {
				// For GitHub Actions the check run ID is the job ID.
				t := &tail{max: 16 * maxLogBytes}
				_, err := c.do(ctx, http.MethodGet, repoPath(ref.Project)+"/actions/jobs/"+strconv.FormatInt(r.ID, 10)+"/logs", nil, nil, t)
				var ae *APIError
				if err != nil && !errors.As(err, &ae) { // a missing log or a token without Actions access is not fatal
					return forge.CIStatus{}, err
				}
				if err == nil {
					fj.Log = cleanLog(string(t.buf))
				}
			}
			st.FailedJobs = append(st.FailedJobs, fj)
		}
	}
	return st, nil
}

// tail is an io.Writer that keeps roughly the last max bytes written to it.
type tail struct {
	buf []byte
	max int
}

func (t *tail) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if len(t.buf) > 2*t.max {
		t.buf = append(t.buf[:0], t.buf[len(t.buf)-t.max:]...)
	}
	return len(p), nil
}

var (
	ansiRE  = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)
	stampRE = regexp.MustCompile(`(?m)^\x{FEFF}?\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d+)?Z `)
)

// cleanLog strips ANSI escape codes and the timestamp GitHub puts on every
// line, and keeps the last maxLogLines lines, at most maxLogBytes.
func cleanLog(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = ansiRE.ReplaceAllString(s, "")
	s = stampRE.ReplaceAllString(s, "")
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > maxLogLines {
		lines = lines[len(lines)-maxLogLines:]
	}
	s = strings.Join(lines, "\n")
	if len(s) > maxLogBytes {
		s = strings.ToValidUTF8(s[len(s)-maxLogBytes:], "")
	}
	return s
}
