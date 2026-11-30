package gitlab

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kjulin/firehose/internal/forge"
)

const (
	token = "glpat-SECRET"
	mrAPI = "/api/v4/projects/g%2Fsub%2Fp/merge_requests/7"
)

var (
	ctx = context.Background()
	ref = forge.ChangeRef{Project: "g/sub/p", IID: 7}
)

// gl is a scripted GitLab. Routes are keyed by "METHOD /escaped/path".
type gl struct {
	t      *testing.T
	routes map[string]http.HandlerFunc
	mu     sync.Mutex
	calls  []string
	bodies map[string]map[string]any // last JSON body per route
	*Client
}

func newGL(t *testing.T) *gl {
	g := &gl{t: t, routes: map[string]http.HandlerFunc{}, bodies: map[string]map[string]any{}}
	g.on("GET /api/v4/user", reply(200, `{"id":1,"username":"bot"}`))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Method + " " + r.URL.EscapedPath()
		g.mu.Lock()
		g.calls = append(g.calls, key)
		if raw, _ := io.ReadAll(r.Body); len(raw) > 0 {
			var body map[string]any
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Errorf("%s: body is not JSON: %v", key, err)
			}
			g.bodies[key] = body
		}
		h := g.routes[key]
		g.mu.Unlock()
		if r.Header.Get("PRIVATE-TOKEN") != token {
			t.Errorf("%s: missing token header", key)
		}
		if h == nil {
			t.Errorf("unexpected request %s", key)
			http.NotFound(w, r)
			return
		}
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	g.Client = New(srv.URL+"/", token, nil)
	g.backoff = time.Millisecond
	return g
}

func (g *gl) on(route string, h http.HandlerFunc) { g.routes[route] = h }

func (g *gl) count(route string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, c := range g.calls {
		if c == route {
			n++
		}
	}
	return n
}

func reply(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		io.WriteString(w, body)
	}
}

func TestParseURL(t *testing.T) {
	tests := []struct {
		in, base, project string
		iid               int
	}{
		{"https://gitlab.example.com/group/proj/-/merge_requests/42", "https://gitlab.example.com", "group/proj", 42},
		{"https://gitlab.example.com/group/sub/deep/proj/-/merge_requests/42/diffs?tab=1", "https://gitlab.example.com", "group/sub/deep/proj", 42},
		{"https://gitlab.example.com/group/proj/-/merge_requests/42#note_1", "https://gitlab.example.com", "group/proj", 42},
		{"http://localhost:8080/group/proj/merge_requests/3/", "http://localhost:8080", "group/proj", 3},
		{in: "https://gitlab.example.com/group/proj/-/issues/42"},
		{in: "https://gitlab.example.com/group/proj/-/merge_requests/abc"},
		{in: "https://gitlab.example.com/group/proj/-/merge_requests/0"},
		{in: "https://gitlab.example.com/-/merge_requests/1"},
		{in: "https://gitlab.example.com/proj/-/merge_requests/1"},
		{in: "gitlab.example.com/group/proj/-/merge_requests/1"},
		{in: "ssh://gitlab.example.com/group/proj/-/merge_requests/1"},
		{in: ""},
	}
	for _, tt := range tests {
		base, r, err := ParseURL(tt.in)
		if tt.base == "" {
			if err == nil {
				t.Errorf("ParseURL(%q) = %q %+v, want error", tt.in, base, r)
			}
			continue
		}
		if err != nil || base != tt.base || r.Project != tt.project || r.IID != tt.iid {
			t.Errorf("ParseURL(%q) = %q %+v %v", tt.in, base, r, err)
		}
	}
}

func TestListOpen(t *testing.T) {
	g := newGL(t)
	route := "GET /api/v4/projects/g%2Fsub%2Fp/merge_requests"
	g.on(route, func(w http.ResponseWriter, r *http.Request) {
		if q := r.URL.Query(); q.Get("state") != "opened" {
			t.Errorf("query = %v", q)
		}
		io.WriteString(w, `[{"iid":12,"state":"opened"},{"iid":3,"state":"opened"}]`)
	})
	refs, err := g.ListOpen(ctx, "g/sub/p")
	if err != nil || len(refs) != 2 || refs[0] != (forge.ChangeRef{Project: "g/sub/p", IID: 12}) || refs[1].IID != 3 {
		t.Fatalf("got %v, %v", refs, err)
	}
	g.on(route, reply(403, `{"message":"403 Forbidden"}`))
	if _, err := g.ListOpen(ctx, "g/sub/p"); err == nil {
		t.Fatal("403: expected an error")
	}
}

func TestGetChange(t *testing.T) {
	const mr = `{"iid":7,"title":"T","description":"D","state":%q,"sha":"abc","draft":false,"work_in_progress":%t,
		"has_conflicts":true,"source_branch":"feat","target_branch":"main","source_project_id":%d,"target_project_id":10,
		"web_url":"https://x/mr/7","author":{"username":"alice"},"reviewers":[{"username":"bob"},{"username":"bot"}],"labels":["a","b"]}`
	tests := []struct {
		state  string
		wip    bool
		source int
		want   forge.State
		srcPrj string
	}{
		{"opened", true, 10, forge.StateOpen, "g/sub/p"},
		{"merged", false, 10, forge.StateMerged, "g/sub/p"},
		{"closed", false, 10, forge.StateClosed, "g/sub/p"},
		{"locked", false, 99, forge.StateClosed, "fork/p"},
	}
	for _, tt := range tests {
		g := newGL(t)
		g.on("GET "+mrAPI, reply(200, fmt.Sprintf(mr, tt.state, tt.wip, tt.source)))
		g.on("GET /api/v4/projects/99", reply(200, `{"path_with_namespace":"fork/p"}`))
		cr, err := g.GetChange(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		want := forge.ChangeRequest{Ref: ref, URL: "https://x/mr/7", Title: "T", Description: "D", Author: "alice",
			Reviewers: []string{"bob", "bot"}, Labels: []string{"a", "b"}, SourceBranch: "feat", TargetBranch: "main",
			SourceProject: tt.srcPrj, HeadSHA: "abc", Draft: tt.wip, State: tt.want, HasConflicts: true}
		if fmt.Sprintf("%+v", cr) != fmt.Sprintf("%+v", want) {
			t.Errorf("%s:\n got %+v\nwant %+v", tt.state, cr, want)
		}
	}

	// While GitLab checks again whether the merge request can be merged, its
	// has_conflicts is false whatever the outcome will be. That is "not
	// known" on an open merge request.
	const checking = `{"iid":7,"state":%q,"sha":"abc","has_conflicts":%t,"merge_status":%q,"source_project_id":10,"target_project_id":10}`
	for _, tt := range []struct {
		state, status     string
		conflict, unknown bool
	}{
		{"opened", "unchecked", false, true},
		{"opened", "checking", false, true},
		{"opened", "cannot_be_merged_recheck", false, true},
		{"opened", "can_be_merged", false, false},
		{"opened", "cannot_be_merged", true, false},
		{"merged", "unchecked", false, false},
	} {
		g := newGL(t)
		g.on("GET "+mrAPI, reply(200, fmt.Sprintf(checking, tt.state, tt.conflict, tt.status)))
		cr, err := g.GetChange(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		if cr.HasConflicts != tt.conflict || cr.ConflictsUnknown != tt.unknown {
			t.Errorf("%s %s: conflicts %v, unknown %v", tt.state, tt.status, cr.HasConflicts, cr.ConflictsUnknown)
		}
	}
}

func TestSelfCached(t *testing.T) {
	g := newGL(t)
	for range 3 {
		if name, err := g.Self(ctx); err != nil || name != "bot" {
			t.Fatalf("Self = %q, %v", name, err)
		}
	}
	if n := g.count("GET /api/v4/user"); n != 1 {
		t.Errorf("GET /user called %d times", n)
	}
}

func TestListCommentsPagination(t *testing.T) {
	g := newGL(t)
	pages := map[string]string{
		"1": `[{"id":"d2","notes":[
			{"id":20,"body":"diff","author":{"username":"alice"},"created_at":"2026-01-02T10:00:00Z","resolvable":true,"resolved":true,
			 "position":{"new_path":"a.go","old_path":"old.go","new_line":12,"old_line":null}},
			{"id":21,"body":"reply","author":{"username":"bob"},"created_at":"2026-01-04T10:00:00Z","resolvable":true,
			 "position":{"new_path":"","old_path":"old.go","new_line":null,"old_line":3}}]}]`,
		"2": `[{"id":"d1","notes":[{"id":10,"body":"added 1 commit","author":{"username":"alice"},"created_at":"2026-01-01T10:00:00Z","system":true}]},
			{"id":"d3","notes":[{"id":30,"body":"plain","author":{"username":"bot"},"created_at":"2026-01-03T10:00:00.5+02:00"}]}]`,
	}
	g.on("GET "+mrAPI+"/discussions", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("per_page") != "100" {
			t.Errorf("per_page = %q", q.Get("per_page"))
		}
		if q.Get("page") == "1" {
			w.Header().Set("X-Next-Page", "2")
		}
		io.WriteString(w, pages[q.Get("page")])
	})
	cs, err := g.ListComments(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range cs {
		got = append(got, fmt.Sprintf("%s/%s %s sys=%t res=%t/%t %s:%d", c.ThreadID, c.ID, c.Author, c.System, c.Resolvable, c.Resolved, c.Path, c.Line))
	}
	want := []string{
		"d1/10 alice sys=true res=false/false :0",
		"d2/20 alice sys=false res=true/true a.go:12",
		"d3/30 bot sys=false res=false/false :0",
		"d2/21 bob sys=false res=true/false old.go:3",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestUpsertComment(t *testing.T) {
	note := func(id int, author, body string) string {
		return fmt.Sprintf(`{"id":"d%d","notes":[{"id":%d,"body":%q,"author":{"username":%q},"created_at":"2026-01-01T00:00:00Z"}]}`, id, id, body, author)
	}
	tests := []struct {
		name        string
		discussions []string
		want        string
	}{
		{"create", []string{note(1, "alice", "hello")}, "POST " + mrAPI + "/notes"},
		{"update", []string{note(1, "alice", "hello"), note(2, "bot", "old <!-- k -->")}, "PUT " + mrAPI + "/notes/2"},
		{"foreign author ignored", []string{note(1, "mallory", "forged <!-- k -->")}, "POST " + mrAPI + "/notes"},
		{"foreign then own", []string{note(1, "mallory", "forged <!-- k -->"), note(5, "bot", "<!-- k -->")}, "PUT " + mrAPI + "/notes/5"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := newGL(t)
			g.on("GET "+mrAPI+"/discussions", reply(200, "["+strings.Join(tt.discussions, ",")+"]"))
			g.on(tt.want, reply(200, `{}`)) // any other write fails the test as unexpected
			if err := g.UpsertComment(ctx, ref, "<!-- k -->", "new <!-- k -->"); err != nil {
				t.Fatal(err)
			}
			if g.count(tt.want) != 1 || g.bodies[tt.want]["body"] != "new <!-- k -->" {
				t.Errorf("calls = %v, body = %v", g.calls, g.bodies[tt.want])
			}
		})
	}
}

func TestPostFinding(t *testing.T) {
	const mr = `{"sha":"head","diff_refs":{"base_sha":"base","start_sha":"start","head_sha":"head"}}`
	disc := "POST " + mrAPI + "/discussions"
	tests := []struct {
		name      string
		sha       string
		f         forge.Finding
		posStatus int    // answer to a discussion with a position; 0: none must be sent
		wantPlain string // body of the discussion without a position; "": none must be sent
		wantErr   bool
	}{
		{name: "on the diff", sha: "head", f: forge.Finding{File: "a.go", Line: 3}, posStatus: 201},
		{name: "position rejected", sha: "head", f: forge.Finding{File: "a.go", Line: 3}, posStatus: 400, wantPlain: "`a.go:3` — body"},
		{name: "position unprocessable", sha: "head", f: forge.Finding{File: "a.go", Line: 3}, posStatus: 422, wantPlain: "`a.go:3` — body"},
		{name: "no line", sha: "head", f: forge.Finding{File: "a.go"}, wantPlain: "`a.go` — body"},
		{name: "no file", sha: "head", f: forge.Finding{Line: 3}, wantPlain: "body"},
		{name: "server error is not a fallback", sha: "head", f: forge.Finding{File: "a.go", Line: 3}, posStatus: 500, wantErr: true},
		{name: "stale diff", sha: "old", f: forge.Finding{File: "a.go", Line: 3}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := newGL(t)
			g.on("GET "+mrAPI, reply(200, mr))
			var withPos, plain []map[string]any
			g.on(disc, func(w http.ResponseWriter, r *http.Request) {
				g.mu.Lock()
				b := g.bodies[disc]
				g.mu.Unlock()
				if b["position"] != nil {
					withPos = append(withPos, b)
					w.WriteHeader(tt.posStatus)
					w.Write([]byte(`{"message":"400 Bad request - Note {:line_code=>[\"can't be blank\"]}"}`))
					return
				}
				plain = append(plain, b)
				w.WriteHeader(201)
				w.Write([]byte(`{}`))
			})
			err := g.PostFinding(ctx, ref, tt.sha, tt.f, "body")
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v", err)
			}
			if tt.sha == "old" && !errors.Is(err, forge.ErrSHAMismatch) {
				t.Errorf("stale diff err = %v", err)
			}
			if (tt.posStatus != 0) != (len(withPos) == 1) {
				t.Errorf("discussions with a position: %v", withPos)
			}
			if tt.posStatus == 201 {
				want := map[string]any{"position_type": "text", "base_sha": "base", "start_sha": "start", "head_sha": "head",
					"new_path": "a.go", "old_path": "a.go", "new_line": 3.0}
				if got := withPos[0]; got["body"] != "body" || fmt.Sprint(got["position"]) != fmt.Sprint(want) {
					t.Errorf("discussion body = %v", got)
				}
			}
			// The fallback is a discussion too, so that it can be resolved.
			if tt.wantPlain == "" && len(plain) != 0 || tt.wantPlain != "" && (len(plain) != 1 || plain[0]["body"] != tt.wantPlain) {
				t.Errorf("discussion without a position = %v, want %q", plain, tt.wantPlain)
			}
		})
	}
}

func TestCIStatusMapping(t *testing.T) {
	tests := []struct {
		status string
		want   forge.CIState
	}{
		{"success", forge.CIGreen},
		{"failed", forge.CIRed},
		{"canceled", forge.CIRed},
		{"canceling", forge.CIRed},
		{"skipped", forge.CINone},
		{"manual", forge.CIRunning},
		{"scheduled", forge.CIRunning},
		{"created", forge.CIRunning},
		{"waiting_for_resource", forge.CIRunning},
		{"preparing", forge.CIRunning},
		{"pending", forge.CIRunning},
		{"running", forge.CIRunning},
		{"", forge.CINone}, // no pipeline for the SHA
	}
	for _, tt := range tests {
		g := newGL(t)
		// Pipeline 3 is newer but for another SHA; 2 is the newest for "abc".
		g.on("GET "+mrAPI+"/pipelines", reply(200, fmt.Sprintf(`[
			{"id":3,"project_id":10,"sha":"other","status":"failed"},
			{"id":1,"project_id":10,"sha":%[1]q,"status":"failed"},
			{"id":2,"project_id":10,"sha":%[1]q,"status":%[2]q,"web_url":"https://x/p/2"}]`,
			map[bool]string{true: "abc", false: "none"}[tt.status != ""], tt.status)))
		g.on("GET /api/v4/projects/10/pipelines/2/jobs", reply(200, `[]`))
		st, err := g.CIStatus(ctx, ref, "abc")
		if err != nil {
			t.Fatal(err)
		}
		if st.State != tt.want || (tt.status != "" && (st.PipelineID != "2" || st.URL != "https://x/p/2")) {
			t.Errorf("%q: %+v, want %s", tt.status, st, tt.want)
		}
	}
}

func TestCIStatusFailedJobs(t *testing.T) {
	g := newGL(t)
	// The pipeline belongs to the fork (project 99), not to the target project.
	g.on("GET "+mrAPI+"/pipelines", reply(200, `[{"id":5,"project_id":99,"sha":"abc","status":"failed"}]`))
	g.on("GET /api/v4/projects/99/pipelines/5/jobs", func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query()["scope[]"]; !slices.Equal(got, []string{"failed"}) {
			t.Errorf("scope[] = %v", got)
		}
		var jobs []string
		if r.URL.Query().Get("page") == "1" {
			w.Header().Set("X-Next-Page", "2")
			jobs = append(jobs, `{"id":100,"name":"lint","allow_failure":true}`)
			for i := 1; i <= 3; i++ {
				jobs = append(jobs, fmt.Sprintf(`{"id":%d,"name":"job%d","web_url":"https://x/j/%d"}`, i, i, i))
			}
		} else {
			for i := 4; i <= 7; i++ {
				jobs = append(jobs, fmt.Sprintf(`{"id":%d,"name":"job%d","web_url":"https://x/j/%d"}`, i, i, i))
			}
		}
		io.WriteString(w, "["+strings.Join(jobs, ",")+"]")
	})
	var long strings.Builder
	for i := 1; i <= 500; i++ {
		fmt.Fprintf(&long, "line %d\r\n", i)
	}
	traces := map[int]http.HandlerFunc{
		1: reply(200, "\x1b[0KRunning with gitlab-runner\n\x1b[0Ksection_start:1700000000:step_script[collapsed=true]\r\x1b[0K\x1b[32;1m$ go test ./...\x1b[0;m\nFAIL: TestX\nsection_end:1700000001:step_script\r\x1b[0K\x1b[31;1mERROR: Job failed: exit code 1\x1b[0;m\n"),
		2: reply(200, long.String()),
		3: reply(404, `{"message":"404 Not found"}`),
		4: reply(200, strings.Repeat("x", 3*maxLogBytes)),
		5: reply(200, "five"),
	}
	for id, h := range traces {
		g.on(fmt.Sprintf("GET /api/v4/projects/99/jobs/%d/trace", id), h)
	}
	st, err := g.CIStatus(ctx, ref, "abc")
	if err != nil {
		t.Fatal(err)
	}
	if st.State != forge.CIRed || len(st.FailedJobs) != 7 {
		t.Fatalf("status = %+v", st)
	}
	j := st.FailedJobs
	if j[0].Name != "job1" || j[0].URL != "https://x/j/1" {
		t.Errorf("job1 = %+v", j[0])
	}
	if want := "Running with gitlab-runner\n$ go test ./...\nFAIL: TestX\nERROR: Job failed: exit code 1"; j[0].Log != want {
		t.Errorf("job1 log = %q, want %q", j[0].Log, want)
	}
	if lines := strings.Split(j[1].Log, "\n"); len(lines) != maxLogLines || lines[0] != "line 301" || lines[199] != "line 500" {
		t.Errorf("job2 log: %d lines, first %q", len(lines), lines[0])
	}
	if j[2].Log != "" || len(j[3].Log) != maxLogBytes || j[4].Log != "five" || j[5].Log != "" || j[6].Log != "" {
		t.Errorf("logs: job3 %q, job4 %d bytes, job5 %q, job6 %q, job7 %q", j[2].Log, len(j[3].Log), j[4].Log, j[5].Log, j[6].Log)
	}
}

func TestApproveMerge(t *testing.T) {
	type action func(*gl) error
	approve := func(g *gl) error { return g.Approve(ctx, ref, "abc") }
	merge := func(g *gl) error { return g.Merge(ctx, ref, "abc") }
	tests := []struct {
		name     string
		route    string
		do       action
		status   int
		body     string
		mismatch bool
		contains string
	}{
		{"approve ok", "POST " + mrAPI + "/approve", approve, 201, `{}`, false, ""},
		{"approve head moved", "POST " + mrAPI + "/approve", approve, 409, `{"message":"SHA does not match HEAD of source branch: def"}`, true, "SHA does not match"},
		{"approve forbidden", "POST " + mrAPI + "/approve", approve, 403, `{"message":"403 Forbidden"}`, false, "token"},
		{"approve unauthorized", "POST " + mrAPI + "/approve", approve, 401, `{"message":"401 Unauthorized"}`, false, "token"},
		{"merge ok", "PUT " + mrAPI + "/merge", merge, 200, `{}`, false, ""},
		{"merge head moved", "PUT " + mrAPI + "/merge", merge, 409, `{"message":"SHA does not match HEAD of source branch: def"}`, true, "SHA does not match"},
		{"merge not allowed", "PUT " + mrAPI + "/merge", merge, 405, `{"message":"405 Method Not Allowed"}`, false, "405 Method Not Allowed"},
		{"merge not acceptable", "PUT " + mrAPI + "/merge", merge, 406, `{"message":"Branch cannot be merged"}`, false, "Branch cannot be merged"},
		{"merge conflicts", "PUT " + mrAPI + "/merge", merge, 422, `{"message":"Branch cannot be merged"}`, false, "Branch cannot be merged"},
		{"merge forbidden", "PUT " + mrAPI + "/merge", merge, 403, `{"message":"403 Forbidden"}`, false, "token"},
		{"merge unavailable is not retried", "PUT " + mrAPI + "/merge", merge, 503, ``, false, "503"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := newGL(t)
			g.on(tt.route, reply(tt.status, tt.body))
			err := tt.do(g)
			if (err != nil) != (tt.status >= 300) || errors.Is(err, forge.ErrSHAMismatch) != tt.mismatch {
				t.Fatalf("err = %v", err)
			}
			if err != nil && !strings.Contains(err.Error(), tt.contains) {
				t.Errorf("err = %q, want it to contain %q", err, tt.contains)
			}
			// A refusal the platform decided on is marked as such; a moved
			// head and a server failure are not.
			if refused := tt.status >= 400 && tt.status < 500 && !tt.mismatch; errors.Is(err, forge.ErrRefused) != refused {
				t.Errorf("errors.Is(err, ErrRefused) = %v for status %d", !refused, tt.status)
			}
			var ae *APIError
			if err != nil && !tt.mismatch && (!errors.As(err, &ae) || ae.Status != tt.status) {
				t.Errorf("err = %v, want *APIError with status %d", err, tt.status)
			}
			if got := g.bodies[tt.route]; len(got) != 1 || got["sha"] != "abc" {
				t.Errorf("request body = %v, want only sha", got)
			}
			if g.count(tt.route) != 1 {
				t.Errorf("%s called %d times", tt.route, g.count(tt.route))
			}
		})
	}

	g := newGL(t) // an empty SHA would switch GitLab's head check off
	if g.Approve(ctx, ref, "") == nil || g.Merge(ctx, ref, "") == nil || len(g.calls) != 0 {
		t.Errorf("empty SHA must be refused locally, calls = %v", g.calls)
	}
}

func TestPermissionOf(t *testing.T) {
	tests := []struct {
		users, member string
		status        int
		want          forge.Permission
	}{
		{`[{"id":5,"username":"alice"}]`, `{"access_level":50}`, 200, forge.PermMaintain},
		{`[{"id":5,"username":"alice"}]`, `{"access_level":40}`, 200, forge.PermMaintain},
		{`[{"id":5,"username":"alice"}]`, `{"access_level":30}`, 200, forge.PermWrite},
		{`[{"id":5,"username":"alice"}]`, `{"access_level":20}`, 200, forge.PermRead},
		{`[{"id":5,"username":"alice"}]`, `{"access_level":10}`, 200, forge.PermRead},
		{`[{"id":5,"username":"alice"}]`, `{"access_level":5}`, 200, forge.PermNone},
		{`[{"id":5,"username":"alice"}]`, `{"message":"404 Not found"}`, 404, forge.PermNone},
		{`[]`, ``, 0, forge.PermNone},
	}
	for _, tt := range tests {
		g := newGL(t)
		g.on("GET /api/v4/users", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("username") != "alice" {
				t.Errorf("query = %s", r.URL.RawQuery)
			}
			io.WriteString(w, tt.users)
		})
		if tt.status != 0 {
			g.on("GET /api/v4/projects/g%2Fsub%2Fp/members/all/5", reply(tt.status, tt.member))
		}
		if p, err := g.PermissionOf(ctx, "g/sub/p", "alice"); err != nil || p != tt.want {
			t.Errorf("%s: got %v, %v, want %v", tt.member, p, err, tt.want)
		}
	}
}

func TestGitRemote(t *testing.T) {
	c := New("https://gitlab.example.com/", token, nil)
	r, _ := c.GitRemote(ctx, "g/sub/p")
	want := "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("oauth2:"+token))
	if r.URL != "https://gitlab.example.com/g/sub/p.git" || r.AuthHeader != want {
		t.Errorf("remote = %+v", r)
	}
	if r, _ := New("https://gitlab.example.com", "", nil).GitRemote(ctx, "g/p"); r.AuthHeader != "" {
		t.Errorf("no token: header = %q", r.AuthHeader)
	}
}

func TestRetry(t *testing.T) {
	tests := []struct {
		name      string
		failures  int // 503 answers before a 200
		wantCalls int
		wantErr   bool
	}{
		{"recovers", 2, 3, false},
		{"gives up after 3 retries", 10, 4, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := newGL(t)
			n := 0
			g.on("GET "+mrAPI, func(w http.ResponseWriter, _ *http.Request) {
				if n++; n <= tt.failures {
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(503)
					return
				}
				io.WriteString(w, `{"sha":"abc"}`)
			})
			_, err := g.GetChange(ctx, ref)
			if (err != nil) != tt.wantErr || n != tt.wantCalls {
				t.Errorf("err = %v after %d calls", err, n)
			}
		})
	}

	t.Run("context ends the wait", func(t *testing.T) {
		g := newGL(t)
		g.on("GET "+mrAPI, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "3600")
			w.WriteHeader(429)
		})
		if d := g.retryDelay("3600", 0); d != maxRetryDelay {
			t.Errorf("delay = %v, want the cap", d)
		}
		cctx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
		defer cancel()
		if _, err := g.GetChange(cctx, ref); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("err = %v", err)
		}
	})
}

func TestTokenNeverInErrors(t *testing.T) {
	g := newGL(t)
	// Even a server that echoes the credential must not get it into an error.
	leak := reply(403, `{"message":"bad token `+token+`"}`)
	g.on("GET /api/v4/user", leak)
	g.on("GET "+mrAPI, leak)
	g.on("GET "+mrAPI+"/discussions", leak)
	g.on("GET "+mrAPI+"/pipelines", leak)
	g.on("POST "+mrAPI+"/approve", leak)
	g.on("PUT "+mrAPI+"/merge", leak)
	g.on("GET /api/v4/users", leak)

	_, e1 := g.Self(ctx)
	_, e2 := g.GetChange(ctx, ref)
	_, e3 := g.ListComments(ctx, ref)
	_, e4 := g.CIStatus(ctx, ref, "abc")
	_, e5 := g.PermissionOf(ctx, "g/sub/p", "alice")
	errs := []error{e1, e2, e3, e4, e5,
		g.UpsertComment(ctx, ref, "k", "k"),
		g.PostFinding(ctx, ref, "abc", forge.Finding{}, "b"),
		g.Approve(ctx, ref, "abc"),
		g.Merge(ctx, ref, "abc"),
	}
	dead := New("http://127.0.0.1:1", token, nil) // transport error
	_, e6 := dead.Self(ctx)
	for i, err := range append(errs, e6) {
		if err == nil {
			t.Errorf("call %d: no error", i)
		} else if strings.Contains(err.Error(), token) || strings.Contains(fmt.Sprintf("%#v", err), token) {
			t.Errorf("call %d leaks the token: %v", i, err)
		}
	}
	var ae *APIError
	if !errors.As(e2, &ae) || ae.Status != 403 || ae.Method != "GET" || ae.Path != "/projects/g%2Fsub%2Fp/merge_requests/7" || ae.Message != "bad token [redacted]" {
		t.Errorf("APIError = %+v", ae)
	}
}

func TestResolveThread(t *testing.T) {
	g := newGL(t)
	var resolved string
	g.on("PUT "+mrAPI+"/discussions/d%2F1", func(w http.ResponseWriter, r *http.Request) {
		resolved = r.URL.Query().Get("resolved")
		w.Write([]byte(`{}`))
	})
	if err := g.ResolveThread(ctx, ref, "d/1"); err != nil {
		t.Fatal(err)
	}
	if resolved != "true" {
		t.Errorf("resolved = %q", resolved)
	}
}
