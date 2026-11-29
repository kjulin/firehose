package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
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
	DetailsURL string `json:"details_url"`
	App        *struct {
		Slug string `json:"slug"`
	} `json:"app"`
}

// commitStatus is one entry of the combined status of a commit: the newest
// status under each context.
type commitStatus struct {
	Context   string `json:"context"`
	State     string `json:"state"` // success | pending | failure | error
	TargetURL string `json:"target_url"`
}

// CIStatus combines the check runs and the commit statuses of sha, without
// the status firehose itself writes with SetStatus.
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
	var statuses []commitStatus
	err = pages(ctx, c, commit+"/status", nil, func(p struct {
		Statuses []commitStatus `json:"statuses"`
	}) {
		statuses = append(statuses, p.Statuses...)
	})
	if err != nil {
		return forge.CIStatus{}, err
	}

	if statuses, err = c.withoutOwnStatus(ctx, commit, statuses); err != nil {
		return forge.CIStatus{}, err
	}

	if runs, err = c.withoutOwnRuns(ctx, ref.Project, runs); err != nil {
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

type workflowRun struct {
	Path  string `json:"path"`  // ".github/workflows/x.yml", sometimes followed by "@ref"
	Event string `json:"event"` // what started the run
}

var actionsRunRE = regexp.MustCompile(`/actions/runs/(\d+)(?:/|$)`)

// withoutOwnRuns removes the checks that firehose's own GitHub Actions
// workflow produces, when firehose runs as a job of one. Otherwise the job
// would wait for itself: it is a check on the very commit whose checks it
// waits for. Earlier runs of the same workflow on the commit are left out
// too, or a cancelled one would count as failed CI for good.
//
// A check is firehose's own only if it belongs to the workflow run firehose
// is in, or to another run of the same workflow file that was started by a
// "pull_request_target" event. Runs started by that event take the workflow
// file from the base branch. Most other events ("pull_request", "push",
// "workflow_dispatch", "merge_group", ...) take it from the head commit, so
// the author of the pull request decides what they do, and a failing job
// could be hidden in a file of the same name. The name of a check is never
// what decides.
//
// The workflow run firehose is in must have no other job: firehose cannot
// tell its own job from a sibling, and leaving out the whole run would hide
// a failing or unfinished sibling. So more than one check in that run is an
// error.
func (c *Client) withoutOwnRuns(ctx context.Context, project string, runs []checkRun) ([]checkRun, error) {
	if c.OwnRunID == 0 {
		return runs, nil
	}
	var out, own []checkRun
	for _, r := range runs {
		id, ok := actionsRunID(r)
		if !ok {
			out = append(out, r)
			continue
		}
		if id == c.OwnRunID {
			own = append(own, r)
			continue
		}
		same, err := c.ownWorkflowRun(ctx, project, id)
		if err != nil {
			return nil, err
		}
		if !same {
			out = append(out, r)
		}
	}
	if len(own) > 1 {
		names := make([]string, len(own))
		for i, r := range own {
			names[i] = r.Name
		}
		return nil, fmt.Errorf("github: firehose's own workflow run %d has %d checks (%s) and firehose cannot tell which is its own: the workflow that runs firehose must have no other job", c.OwnRunID, len(own), strings.Join(names, ", "))
	}
	return out, nil
}

// actionsRunID is the ID of the GitHub Actions workflow run a check belongs
// to; false for a check that is not a GitHub Actions job.
func actionsRunID(r checkRun) (int64, bool) {
	if r.App == nil || r.App.Slug != "github-actions" {
		return 0, false
	}
	m := actionsRunRE.FindStringSubmatch(r.DetailsURL)
	if m == nil {
		m = actionsRunRE.FindStringSubmatch(r.HTMLURL)
	}
	if m == nil {
		return 0, false
	}
	id, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return 0, false
	}
	return id, true
}

// ownWorkflowRun reports whether the workflow run id, which is not the run
// firehose is in, is another run of firehose's own workflow.
func (c *Client) ownWorkflowRun(ctx context.Context, project string, id int64) (bool, error) {
	if c.OwnWorkflow == "" {
		return false, nil
	}
	c.mu.Lock()
	wr, known := c.workflow[id]
	c.mu.Unlock()
	if !known {
		if _, err := c.do(ctx, http.MethodGet, repoPath(project)+"/actions/runs/"+strconv.FormatInt(id, 10), nil, nil, &wr); err != nil {
			return false, fmt.Errorf("github: reading workflow run %d to tell firehose's own checks from CI (the token needs read access to Actions): %w", id, err)
		}
		c.mu.Lock()
		if c.workflow == nil {
			c.workflow = map[int64]workflowRun{}
		}
		c.workflow[id] = wr
		c.mu.Unlock()
	}
	path, _, _ := strings.Cut(wr.Path, "@")
	return path == c.OwnWorkflow && wr.Event == "pull_request_target", nil
}

// maxStatusDescription is the longest description GitHub accepts.
const maxStatusDescription = 140

// SetStatus writes firehose's commit status for sha, under StatusContext.
func (c *Client) SetStatus(ctx context.Context, ref forge.ChangeRef, sha string, s forge.CommitStatus) error {
	if sha == "" {
		return errors.New("github: set status: empty SHA")
	}
	desc := strings.Join(strings.Fields(s.Description), " ")
	if r := []rune(desc); len(r) > maxStatusDescription {
		desc = string(r[:maxStatusDescription-1]) + "…"
	}
	body := map[string]string{"state": string(s.State), "context": c.StatusContext, "description": desc}
	if s.URL != "" {
		body["target_url"] = s.URL
	}
	_, err := c.do(ctx, http.MethodPost, repoPath(ref.Project)+"/statuses/"+sha, nil, body, nil)
	return err
}

// withoutOwnStatus removes firehose's own commit status from statuses, so
// that firehose does not wait for itself or take its own "waiting for a
// person" for unfinished CI.
//
// The name alone does not decide it: a status under the same name that
// someone else wrote is CI like any other, or a failing check could be hidden
// by naming it after firehose. So when the name occurs, the history of the
// commit's statuses is read, and the status is left out only if its newest
// entry was written by firehose's own account, or by one of StatusAccounts:
// a dry run writes nothing, so the line it meets is that of the account
// firehose usually runs under.
func (c *Client) withoutOwnStatus(ctx context.Context, commit string, statuses []commitStatus) ([]commitStatus, error) {
	own := slices.IndexFunc(statuses, func(s commitStatus) bool { return s.Context == c.StatusContext })
	if own < 0 || c.StatusContext == "" {
		return statuses, nil
	}
	self, err := c.Self(ctx)
	if err != nil {
		return nil, err
	}
	// The history is newest first, so the first entry under the name is the
	// one the combined status shows.
	history, err := list[struct {
		Context string `json:"context"`
		Creator struct {
			Login string `json:"login"`
		} `json:"creator"`
	}](ctx, c, commit+"/statuses", nil)
	if err != nil {
		return nil, err
	}
	for _, h := range history {
		if h.Context != c.StatusContext {
			continue
		}
		if h.Creator.Login != self && !slices.ContainsFunc(c.StatusAccounts, func(a string) bool { return strings.EqualFold(a, h.Creator.Login) }) {
			return statuses, nil
		}
		return slices.Delete(slices.Clone(statuses), own, own+1), nil
	}
	return statuses, nil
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
