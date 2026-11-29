package gitlab

import (
	"context"
	"errors"
	"net/http"
	"net/url"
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

type pipeline struct {
	ID        int    `json:"id"`
	ProjectID int    `json:"project_id"`
	SHA       string `json:"sha"`
	Status    string `json:"status"`
	WebURL    string `json:"web_url"`
}

// SetStatus does nothing on GitLab yet. An external commit status there is
// attached to a pipeline of the commit, so a pending line from firehose could
// make the very pipeline firehose waits for count as running. That has to be
// tried against a real project first.
func (c *Client) SetStatus(context.Context, forge.ChangeRef, string, forge.CommitStatus) error {
	return nil
}

// CIStatus reports the newest merge request pipeline that ran on sha.
//
// success is green; failed, canceled and canceling are red; skipped counts as
// no pipeline. Every other status is running, including manual: a pipeline
// blocked on a manual job stays "running" until someone plays or cancels it.
//
// For a red pipeline the failed jobs are listed (jobs that are allowed to fail
// are left out) and the first few carry the tail of their log.
func (c *Client) CIStatus(ctx context.Context, ref forge.ChangeRef, sha string) (forge.CIStatus, error) {
	pipelines, err := list[pipeline](ctx, c, mrPath(ref)+"/pipelines", nil)
	if err != nil {
		return forge.CIStatus{}, err
	}
	var p *pipeline
	for i := range pipelines {
		if pipelines[i].SHA == sha && (p == nil || pipelines[i].ID > p.ID) {
			p = &pipelines[i]
		}
	}
	if p == nil {
		return forge.CIStatus{State: forge.CINone}, nil
	}
	st := forge.CIStatus{State: forge.CIRunning, PipelineID: strconv.Itoa(p.ID), URL: p.WebURL}
	switch p.Status {
	case "success":
		st.State = forge.CIGreen
	case "skipped":
		st.State = forge.CINone
	case "failed", "canceled", "canceling":
		st.State = forge.CIRed
		// The pipeline of a fork merge request lives in the source project.
		project := projectPath(ref.Project)
		if p.ProjectID != 0 {
			project = "/projects/" + strconv.Itoa(p.ProjectID)
		}
		if st.FailedJobs, err = c.failedJobs(ctx, project, p.ID); err != nil {
			return forge.CIStatus{}, err
		}
	}
	return st, nil
}

func (c *Client) failedJobs(ctx context.Context, project string, pipelineID int) ([]forge.FailedJob, error) {
	type job struct {
		ID           int    `json:"id"`
		Name         string `json:"name"`
		WebURL       string `json:"web_url"`
		AllowFailure bool   `json:"allow_failure"`
	}
	jobs, err := list[job](ctx, c, project+"/pipelines/"+strconv.Itoa(pipelineID)+"/jobs", url.Values{"scope[]": {"failed"}})
	if err != nil {
		return nil, err
	}
	var out []forge.FailedJob
	for _, j := range jobs {
		if j.AllowFailure {
			continue
		}
		fj := forge.FailedJob{Name: j.Name, URL: j.WebURL}
		if len(out) < maxJobLogs {
			t := &tail{max: 16 * maxLogBytes} // room for escape codes that are stripped later
			_, err := c.do(ctx, http.MethodGet, project+"/jobs/"+strconv.Itoa(j.ID)+"/trace", nil, nil, t)
			var ae *APIError
			if err != nil && !errors.As(err, &ae) { // a missing or erased log is not fatal
				return nil, err
			}
			if err == nil {
				fj.Log = cleanLog(string(t.buf))
			}
		}
		out = append(out, fj)
	}
	return out, nil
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
	ansiRE    = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)
	sectionRE = regexp.MustCompile(`section_(?:start|end):\d+:[^\r\n]*\r?`)
)

// cleanLog strips ANSI escape codes and GitLab section markers and keeps the
// last maxLogLines lines, at most maxLogBytes.
func cleanLog(s string) string {
	s = ansiRE.ReplaceAllString(s, "")
	s = sectionRE.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "\r\n", "\n")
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
