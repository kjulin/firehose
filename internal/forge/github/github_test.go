package github

import (
	"context"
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
	token = "ghp_SECRET"
	repo  = "/api/v3/repos/o/r"
	prAPI = repo + "/pulls/7"
	sha   = "aaaa"
)

var (
	ctx = context.Background()
	ref = forge.ChangeRef{Project: "o/r", IID: 7}
)

// gh is a scripted GitHub. Routes are keyed by "METHOD /path".
type gh struct {
	t      *testing.T
	url    string
	routes map[string]http.HandlerFunc
	mu     sync.Mutex
	calls  []string
	bodies map[string]map[string]any // last JSON body per route
	*Client
}

func newGH(t *testing.T) *gh {
	g := &gh{t: t, routes: map[string]http.HandlerFunc{}, bodies: map[string]map[string]any{}}
	g.on("GET /api/v3/user", reply(200, `{"login":"bot"}`))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Method + " " + r.URL.Path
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
		if r.Header.Get("Authorization") != "Bearer "+token {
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
	g.url = srv.URL
	g.Client = New(srv.URL+"/", token, nil)
	g.backoff = time.Millisecond
	return g
}

func (g *gh) on(route string, h http.HandlerFunc) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.routes[route] = h
}

func (g *gh) called(route string) int {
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

func (g *gh) body(route string) map[string]any {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.bodies[route]
}

func reply(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		io.WriteString(w, body)
	}
}

// seq replies with each body in turn, repeating the last.
func seq(bodies ...string) http.HandlerFunc {
	var mu sync.Mutex
	i := 0
	return func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		b := bodies[min(i, len(bodies)-1)]
		i++
		mu.Unlock()
		io.WriteString(w, b)
	}
}

func pr(head string) string {
	return fmt.Sprintf(`{"title":"T","body":"D","state":"open","draft":true,"mergeable":false,"html_url":"https://x/o/r/pull/7",
		"user":{"login":"alice"},"labels":[{"name":"firehose"}],"requested_reviewers":[{"login":"bob"}],
		"head":{"ref":"feat","sha":%q,"repo":{"full_name":"O/R"}},"base":{"ref":"main"}}`, head)
}

func TestNewPicksAPIHost(t *testing.T) {
	if c := New("https://github.com", "", nil); c.api != "https://api.github.com" || c.graphql != "https://api.github.com/graphql" {
		t.Errorf("github.com: api %q graphql %q", c.api, c.graphql)
	}
	if c := New("https://ghe.example.com/", "", nil); c.api != "https://ghe.example.com/api/v3" || c.graphql != "https://ghe.example.com/api/graphql" {
		t.Errorf("enterprise: api %q graphql %q", c.api, c.graphql)
	}
}

func TestParseURL(t *testing.T) {
	base, r, err := ParseURL("https://github.com/kjulin/firehose/pull/12/files?x=1#y")
	if err != nil || base != "https://github.com" || r != (forge.ChangeRef{Project: "kjulin/firehose", IID: 12}) {
		t.Fatalf("got %q %+v %v", base, r, err)
	}
	for _, bad := range []string{"", "github.com/o/r/pull/1", "https://github.com/o/r/issues/1", "https://github.com/o/r/pull/x", "https://github.com/o/r/pull/0", "https://github.com/o/pull/1"} {
		if _, _, err := ParseURL(bad); err == nil {
			t.Errorf("%q: expected an error", bad)
		}
	}
}

func TestListOpen(t *testing.T) {
	g := newGH(t)
	g.on("GET "+repo+"/pulls", func(w http.ResponseWriter, r *http.Request) {
		if q := r.URL.Query(); q.Get("state") != "open" || q.Get("per_page") != "100" {
			t.Errorf("query = %v", q)
		}
		io.WriteString(w, `[{"number":12,"state":"open"},{"number":3,"state":"open"}]`)
	})
	refs, err := g.ListOpen(ctx, "o/r")
	want := []forge.ChangeRef{{Project: "o/r", IID: 12}, {Project: "o/r", IID: 3}}
	if err != nil || !slices.Equal(refs, want) {
		t.Fatalf("got %v, %v", refs, err)
	}
	g.on("GET "+repo+"/pulls", reply(200, `[]`))
	if refs, err := g.ListOpen(ctx, "o/r"); err != nil || len(refs) != 0 {
		t.Fatalf("empty: got %v, %v", refs, err)
	}
	g.on("GET "+repo+"/pulls", reply(404, `{"message":"Not Found"}`))
	if _, err := g.ListOpen(ctx, "o/r"); err == nil {
		t.Fatal("404: expected an error")
	}
}

func TestGetChange(t *testing.T) {
	g := newGH(t)
	g.on("GET "+prAPI, reply(200, pr(sha)))
	cr, err := g.GetChange(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	want := forge.ChangeRequest{Ref: ref, URL: "https://x/o/r/pull/7", Title: "T", Description: "D", Author: "alice",
		Reviewers: []string{"bob"}, Labels: []string{"firehose"}, SourceBranch: "feat", TargetBranch: "main",
		SourceProject: "o/r", HeadSHA: sha, Draft: true, State: forge.StateOpen, HasConflicts: true}
	if fmt.Sprintf("%+v", cr) != fmt.Sprintf("%+v", want) {
		t.Errorf("got  %+v\nwant %+v", cr, want)
	}

	g.on("GET "+prAPI, reply(200, `{"state":"closed","merged":true,"mergeable":null,"head":{"sha":"b","repo":{"full_name":"fork/r"}},"base":{"ref":"main"}}`))
	cr, _ = g.GetChange(ctx, ref)
	if cr.State != forge.StateMerged || cr.HasConflicts || cr.ConflictsUnknown || cr.SourceProject != "fork/r" {
		t.Errorf("merged fork: %+v", cr)
	}

	// While GitHub computes whether an open pull request can be merged, it
	// answers null. That is "not known", not "no conflicts".
	g.on("GET "+prAPI, reply(200, `{"state":"open","mergeable":null,"head":{"sha":"b"},"base":{"ref":"main"}}`))
	cr, _ = g.GetChange(ctx, ref)
	if cr.State != forge.StateOpen || cr.HasConflicts || !cr.ConflictsUnknown {
		t.Errorf("mergeable null: %+v", cr)
	}
}

func TestListComments(t *testing.T) {
	g := newGH(t)
	// Two pages of conversation comments.
	g.on("GET "+repo+"/issues/7/comments", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			io.WriteString(w, `[{"id":2,"body":"second","user":{"login":"bot"},"created_at":"2026-01-01T00:00:04Z"}]`)
			return
		}
		if r.URL.Query().Get("per_page") != "100" {
			t.Errorf("per_page not set")
		}
		w.Header().Set("Link", fmt.Sprintf(`<%s%s/issues/7/comments?page=2>; rel="next", <x>; rel="last"`, g.url, repo))
		io.WriteString(w, `[{"id":1,"body":"first","user":{"login":"alice"},"created_at":"2026-01-01T00:00:01Z"}]`)
	})
	g.on("POST /api/graphql", reply(200, `{"data":{"repository":{"pullRequest":{"reviewThreads":{"pageInfo":{"hasNextPage":false},"nodes":[
		{"id":"T1","isResolved":true,"comments":{"nodes":[
			{"databaseId":10,"body":"thread","createdAt":"2026-01-01T00:00:02Z","path":"a.go","line":null,"originalLine":5,"author":{"login":"firehose","__typename":"Bot"}},
			{"databaseId":11,"body":"reply","createdAt":"2026-01-01T00:00:05Z","path":"a.go","line":6,"author":null}]}}]}}}}}`))
	g.on("GET "+prAPI+"/reviews", reply(200, `[{"id":20,"body":"","user":{"login":"bob"},"submitted_at":"2026-01-01T00:00:03Z"},
		{"id":21,"body":"looks off","user":{"login":"bob"},"submitted_at":"2026-01-01T00:00:03Z"}]`))

	cs, err := g.ListComments(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range cs {
		got = append(got, fmt.Sprintf("%s|%s|%s|%s|%v|%v|%s:%d", c.ID, c.ThreadID, c.Author, c.Body, c.Resolvable, c.Resolved, c.Path, c.Line))
	}
	want := []string{
		"1|comment-1|alice|first|false|false|:0",
		"10|T1|firehose[bot]|thread|true|true|a.go:5",
		"21|review-21|bob|looks off|false|false|:0",
		"2|comment-2|bot|second|false|false|:0",
		"11|T1||reply|true|true|a.go:6",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if v := g.body("POST /api/graphql")["variables"].(map[string]any); v["owner"] != "o" || v["name"] != "r" || v["number"] != float64(7) {
		t.Errorf("graphql variables: %v", v)
	}
}

func TestGraphQLError(t *testing.T) {
	g := newGH(t)
	g.on("GET "+repo+"/issues/7/comments", reply(200, `[]`))
	g.on("POST /api/graphql", reply(200, `{"errors":[{"message":"nope"}]}`))
	if _, err := g.ListComments(ctx, ref); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Errorf("err = %v", err)
	}
}

func TestUpsertComment(t *testing.T) {
	g := newGH(t)
	g.on("GET "+repo+"/issues/7/comments", reply(200, `[
		{"id":1,"body":"KEY by someone else","user":{"login":"mallory"}},
		{"id":2,"body":"old KEY","user":{"login":"bot"}}]`))
	g.on("PATCH "+repo+"/issues/comments/2", reply(200, `{}`))
	g.on("POST "+repo+"/issues/7/comments", reply(201, `{}`))

	if err := g.UpsertComment(ctx, ref, "KEY", "new KEY"); err != nil {
		t.Fatal(err)
	}
	if g.called("PATCH "+repo+"/issues/comments/2") != 1 || g.called("POST "+repo+"/issues/7/comments") != 0 {
		t.Errorf("expected an update of comment 2, calls: %v", g.calls)
	}
	if err := g.UpsertComment(ctx, ref, "OTHER", "x OTHER"); err != nil {
		t.Fatal(err)
	}
	if g.called("POST "+repo+"/issues/7/comments") != 1 {
		t.Errorf("expected a new comment, calls: %v", g.calls)
	}
	if err := g.UpsertComment(ctx, ref, "", "x"); err == nil {
		t.Error("empty key: expected an error")
	}
}

func TestPostFinding(t *testing.T) {
	g := newGH(t)
	g.on("GET "+prAPI, reply(200, pr(sha)))
	g.on("POST "+prAPI+"/comments", reply(201, `{}`))
	f := forge.Finding{File: "a.go", Line: 3}
	if err := g.PostFinding(ctx, ref, sha, f, "body"); err != nil {
		t.Fatal(err)
	}
	b := g.body("POST " + prAPI + "/comments")
	if b["commit_id"] != sha || b["path"] != "a.go" || b["line"] != float64(3) || b["side"] != "RIGHT" {
		t.Errorf("review comment body: %v", b)
	}

	// A line outside the diff: a review comment on the file, still a thread.
	var posted []map[string]any
	g.on("POST "+prAPI+"/comments", func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		b := g.bodies["POST "+prAPI+"/comments"]
		posted = append(posted, b)
		g.mu.Unlock()
		if b["subject_type"] == "file" {
			w.WriteHeader(201)
			w.Write([]byte(`{}`))
			return
		}
		w.WriteHeader(422)
		w.Write([]byte(`{"message":"Validation Failed","errors":[{"field":"line"}]}`))
	})
	if err := g.PostFinding(ctx, ref, sha, f, "body"); err != nil {
		t.Fatal(err)
	}
	if len(posted) != 2 || posted[1]["subject_type"] != "file" || posted[1]["path"] != "a.go" || posted[1]["commit_id"] != sha ||
		posted[1]["body"] != "`a.go:3` — body" || posted[1]["line"] != nil {
		t.Errorf("file comment: %v", posted)
	}

	// A file that is not in the diff at all: a conversation comment.
	g.on("POST "+prAPI+"/comments", reply(422, `{"message":"Validation Failed","errors":[{"field":"path"}]}`))
	g.on("POST "+repo+"/issues/7/comments", reply(201, `{}`))
	if err := g.PostFinding(ctx, ref, sha, f, "body"); err != nil {
		t.Fatal(err)
	}
	if got := g.body("POST " + repo + "/issues/7/comments")["body"]; got != "`a.go:3` — body" {
		t.Errorf("fallback body: %q", got)
	}

	if err := g.PostFinding(ctx, ref, "other", f, "body"); !errors.Is(err, forge.ErrSHAMismatch) {
		t.Errorf("moved head: err = %v", err)
	}
}

func TestCIStatus(t *testing.T) {
	run := func(name, status, conclusion string) string {
		return fmt.Sprintf(`{"id":5,"name":%q,"status":%q,"conclusion":%q,"html_url":"u","app":{"slug":"github-actions"}}`, name, status, conclusion)
	}
	tests := []struct {
		name     string
		runs     []string
		statuses string
		want     forge.CIState
		failed   []string
	}{
		{"nothing", nil, `[]`, forge.CINone, nil},
		{"all passed", []string{run("a", "completed", "success"), run("b", "completed", "skipped"), run("c", "completed", "neutral")}, `[{"context":"s","state":"success"}]`, forge.CIGreen, nil},
		{"still running", []string{run("a", "completed", "failure"), run("b", "in_progress", "")}, `[]`, forge.CIRunning, nil},
		{"pending status", []string{run("a", "completed", "success")}, `[{"context":"s","state":"pending"}]`, forge.CIRunning, nil},
		{"failed", []string{run("a", "completed", "success"), run("b", "completed", "failure"), run("c", "completed", "cancelled")}, `[{"context":"s","state":"error","target_url":"t"}]`, forge.CIRed, []string{"b", "c", "s"}},
		{"only a status", nil, `[{"context":"s","state":"success"}]`, forge.CIGreen, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := newGH(t)
			g.on("GET "+repo+"/commits/"+sha+"/check-runs", reply(200, `{"total_count":0,"check_runs":[`+strings.Join(tt.runs, ",")+`]}`))
			g.on("GET "+repo+"/commits/"+sha+"/status", reply(200, `{"state":"x","statuses":`+tt.statuses+`}`))
			g.on("GET "+repo+"/actions/jobs/5/logs", reply(200, "2026-01-01T00:00:00.1234567Z \x1b[31mFAIL\x1b[0m test\r\n2026-01-01T00:00:01.0000000Z exit 1\r\n"))
			st, err := g.CIStatus(ctx, ref, sha)
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, j := range st.FailedJobs {
				names = append(names, j.Name)
			}
			if st.State != tt.want || !slices.Equal(names, tt.failed) {
				t.Errorf("got %s %v, want %s %v", st.State, names, tt.want, tt.failed)
			}
			if st.State == forge.CIRed {
				if st.FailedJobs[0].Log != "FAIL test\nexit 1" {
					t.Errorf("log = %q", st.FailedJobs[0].Log)
				}
				if st.FailedJobs[2].Log != "" || st.FailedJobs[2].URL != "t" {
					t.Errorf("status job: %+v", st.FailedJobs[2])
				}
			}
			if !strings.HasSuffix(st.URL, "/o/r/pull/7/checks") {
				t.Errorf("URL = %q", st.URL)
			}
		})
	}
}

func TestSetStatus(t *testing.T) {
	g := newGH(t)
	route := "POST " + repo + "/statuses/" + sha
	g.on(route, reply(201, `{}`))
	long := strings.Repeat("waiting for a person ", 20)
	if err := g.SetStatus(ctx, ref, sha, forge.CommitStatus{State: forge.StatusPending, Description: "  two\nlines ", URL: "https://x/pr"}); err != nil {
		t.Fatal(err)
	}
	if b := g.body(route); b["state"] != "pending" || b["context"] != "firehose" || b["description"] != "two lines" || b["target_url"] != "https://x/pr" {
		t.Errorf("body = %v", b)
	}
	// GitHub rejects a description of more than 140 characters.
	g.StatusContext = "review-bot"
	if err := g.SetStatus(ctx, ref, sha, forge.CommitStatus{State: forge.StatusSuccess, Description: long}); err != nil {
		t.Fatal(err)
	}
	b := g.body(route)
	if d := []rune(b["description"].(string)); len(d) != 140 || d[139] != '…' {
		t.Errorf("description has %d characters: %q", len(d), string(d))
	}
	if _, has := b["target_url"]; has || b["context"] != "review-bot" {
		t.Errorf("body = %v", b)
	}
	if err := g.SetStatus(ctx, ref, "", forge.CommitStatus{State: forge.StatusSuccess}); err == nil {
		t.Error("empty SHA: expected an error")
	}
}

// Firehose's own status is not CI. A status of the same name that someone
// else wrote is.
func TestCIStatusLeavesOutFirehosesOwnStatus(t *testing.T) {
	history := func(creators ...string) string {
		var items []string
		for _, c := range creators {
			items = append(items, `{"context":"firehose","state":"pending","creator":{"login":"`+c+`"}}`)
		}
		return `[{"context":"other","creator":{"login":"ci"}},` + strings.Join(items, ",") + `]`
	}
	tests := []struct {
		name     string
		statuses string
		history  string // newest first
		want     forge.CIState
		lookups  int
	}{
		{"own pending line is ignored", `[{"context":"ci","state":"success"},{"context":"firehose","state":"pending"}]`, history("bot"), forge.CIGreen, 1},
		{"own line alone is no CI at all", `[{"context":"firehose","state":"pending"}]`, history("bot"), forge.CINone, 1},
		{"own error line does not make CI red", `[{"context":"ci","state":"success"},{"context":"firehose","state":"error"}]`, history("bot", "bot"), forge.CIGreen, 1},
		{"someone else's status under the name counts", `[{"context":"ci","state":"success"},{"context":"firehose","state":"failure"}]`, history("mallory"), forge.CIRed, 1},
		{"someone else overwrote firehose's line", `[{"context":"firehose","state":"pending"}]`, history("mallory", "bot"), forge.CIRunning, 1},
		{"name in the status but not in the history counts", `[{"context":"firehose","state":"pending"}]`, `[]`, forge.CIRunning, 1},
		{"no line of that name: the history is not read", `[{"context":"ci","state":"success"}]`, history("bot"), forge.CIGreen, 0},
		{"pending line of a configured account is ignored", `[{"context":"ci","state":"success"},{"context":"firehose","state":"pending"}]`, history("Team-Bot"), forge.CIGreen, 1},
		{"error line of a configured account does not make CI red", `[{"context":"ci","state":"success"},{"context":"firehose","state":"error"}]`, history("team-bot", "mallory"), forge.CIGreen, 1},
		{"someone else overwrote a configured account's line", `[{"context":"firehose","state":"pending"}]`, history("mallory", "team-bot"), forge.CIRunning, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := newGH(t)
			g.StatusAccounts = []string{"team-bot"}
			g.on("GET "+repo+"/commits/"+sha+"/check-runs", reply(200, `{"check_runs":[]}`))
			g.on("GET "+repo+"/commits/"+sha+"/status", reply(200, `{"statuses":`+tt.statuses+`}`))
			g.on("GET "+repo+"/commits/"+sha+"/statuses", reply(200, tt.history))
			st, err := g.CIStatus(ctx, ref, sha)
			if err != nil || st.State != tt.want {
				t.Errorf("got %s, %v; want %s", st.State, err, tt.want)
			}
			if n := g.called("GET " + repo + "/commits/" + sha + "/statuses"); n != tt.lookups {
				t.Errorf("history read %d times, want %d", n, tt.lookups)
			}
		})
	}

	// If the history cannot be read, firehose does not guess.
	g := newGH(t)
	g.on("GET "+repo+"/commits/"+sha+"/check-runs", reply(200, `{"check_runs":[]}`))
	g.on("GET "+repo+"/commits/"+sha+"/status", reply(200, `{"statuses":[{"context":"firehose","state":"pending"}]}`))
	g.on("GET "+repo+"/commits/"+sha+"/statuses", reply(403, `{"message":"no"}`))
	if _, err := g.CIStatus(ctx, ref, sha); err == nil {
		t.Error("unreadable history: expected an error")
	}
}

// As a GitHub Actions job, firehose is a check on the commit it waits for.
func TestCIStatusLeavesOutFirehosesOwnWorkflow(t *testing.T) {
	check := func(name, status, conclusion, app string, run int) string {
		return fmt.Sprintf(`{"id":%d,"name":%q,"status":%q,"conclusion":%q,"details_url":"https://github.com/o/r/actions/runs/%d/job/1","app":{"slug":%q}}`, run, name, status, conclusion, run, app)
	}
	const own = ".github/workflows/firehose.yml"
	tests := []struct {
		name     string
		runID    int64
		workflow string
		checks   []string
		runs     map[int]string // other workflow runs, as the API describes them
		want     forge.CIState
		lookups  int
	}{
		{"own job in progress is not waited for", 100, own,
			[]string{check("tests", "completed", "success", "github-actions", 7), check("firehose", "in_progress", "", "github-actions", 100)},
			map[int]string{7: `{"path":".github/workflows/ci.yml","event":"pull_request"}`}, forge.CIGreen, 1},
		{"own job alone is no CI", 100, own,
			[]string{check("firehose", "in_progress", "", "github-actions", 100)}, nil, forge.CINone, 0},
		{"an earlier cancelled run of the same workflow is not failed CI", 100, own,
			[]string{check("tests", "completed", "success", "github-actions", 7), check("firehose", "completed", "cancelled", "github-actions", 90)},
			map[int]string{7: `{"path":".github/workflows/ci.yml","event":"push"}`, 90: `{"path":".github/workflows/firehose.yml@refs/heads/main","event":"pull_request_target"}`}, forge.CIGreen, 2},
		{"same file name, run from the pull request's own copy: that is CI", 100, own,
			[]string{check("firehose", "completed", "failure", "github-actions", 91)},
			map[int]string{91: `{"path":".github/workflows/firehose.yml","event":"pull_request"}`}, forge.CIRed, 1},
		{"same file name, run started by a push: that is CI", 100, own,
			[]string{check("firehose", "completed", "failure", "github-actions", 91)},
			map[int]string{91: `{"path":".github/workflows/firehose.yml","event":"push"}`}, forge.CIRed, 1},
		{"same file name, run started by hand on the branch: that is CI", 100, own,
			[]string{check("firehose", "completed", "failure", "github-actions", 91)},
			map[int]string{91: `{"path":".github/workflows/firehose.yml","event":"workflow_dispatch"}`}, forge.CIRed, 1},
		{"a check named firehose from another workflow is CI", 100, own,
			[]string{check("firehose", "completed", "failure", "github-actions", 7)},
			map[int]string{7: `{"path":".github/workflows/ci.yml","event":"pull_request"}`}, forge.CIRed, 1},
		{"a check of another app with the same run number is CI", 100, own,
			[]string{check("deploy", "completed", "failure", "some-app", 100)}, nil, forge.CIRed, 0},
		{"without a known workflow only the own run is left out", 100, "",
			[]string{check("firehose", "in_progress", "", "github-actions", 100), check("firehose", "completed", "cancelled", "github-actions", 90)},
			nil, forge.CIRed, 0},
		{"outside Actions nothing is left out", 0, "",
			[]string{check("firehose", "in_progress", "", "github-actions", 100)}, nil, forge.CIRunning, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := newGH(t)
			g.OwnRunID, g.OwnWorkflow = tt.runID, tt.workflow
			g.on("GET "+repo+"/commits/"+sha+"/check-runs", reply(200, `{"check_runs":[`+strings.Join(tt.checks, ",")+`]}`))
			g.on("GET "+repo+"/commits/"+sha+"/status", reply(200, `{"statuses":[]}`))
			for id, body := range tt.runs {
				g.on(fmt.Sprintf("GET %s/actions/runs/%d", repo, id), reply(200, body))
			}
			// A failed check has its log fetched; the test does not care.
			for _, id := range []int{7, 90, 91, 100} {
				g.on(fmt.Sprintf("GET %s/actions/jobs/%d/logs", repo, id), reply(404, `{}`))
			}
			lookups := func() int {
				n := 0
				for id := range tt.runs {
					n += g.called(fmt.Sprintf("GET %s/actions/runs/%d", repo, id))
				}
				return n
			}
			for i := 0; i < 2; i++ { // the second time, what a run is comes from memory
				st, err := g.CIStatus(ctx, ref, sha)
				if err != nil || st.State != tt.want {
					t.Fatalf("got %s, %v; want %s", st.State, err, tt.want)
				}
			}
			if n := lookups(); n != tt.lookups {
				t.Errorf("%d workflow run lookups, want %d", n, tt.lookups)
			}
		})
	}

	// A sibling job in firehose's own workflow run is not silently left out
	// with it: firehose cannot tell the two apart, so it reports an error.
	sib := newGH(t)
	sib.OwnRunID, sib.OwnWorkflow = 100, own
	sib.on("GET "+repo+"/commits/"+sha+"/check-runs", reply(200, `{"check_runs":[`+
		check("lint", "completed", "success", "github-actions", 7)+","+
		check("firehose", "in_progress", "", "github-actions", 100)+","+
		check("tests", "completed", "failure", "github-actions", 100)+`]}`))
	sib.on("GET "+repo+"/commits/"+sha+"/status", reply(200, `{"statuses":[]}`))
	sib.on("GET "+repo+"/actions/runs/7", reply(200, `{"path":".github/workflows/ci.yml","event":"pull_request"}`))
	if st, err := sib.CIStatus(ctx, ref, sha); err == nil || !strings.Contains(err.Error(), "must have no other job") {
		t.Errorf("sibling job in the own run: state %s, err = %v", st.State, err)
	}

	// If a run cannot be read, firehose does not guess that it is its own.
	g := newGH(t)
	g.OwnRunID, g.OwnWorkflow = 100, own
	g.on("GET "+repo+"/commits/"+sha+"/check-runs", reply(200, `{"check_runs":[`+check("x", "completed", "failure", "github-actions", 7)+`]}`))
	g.on("GET "+repo+"/commits/"+sha+"/status", reply(200, `{"statuses":[]}`))
	g.on("GET "+repo+"/actions/runs/7", reply(403, `{"message":"Resource not accessible"}`))
	if _, err := g.CIStatus(ctx, ref, sha); err == nil || !strings.Contains(err.Error(), "read access to Actions") {
		t.Errorf("unreadable run: err = %v", err)
	}
}

func TestCIStatusLogNotReadable(t *testing.T) {
	g := newGH(t)
	g.on("GET "+repo+"/commits/"+sha+"/check-runs", reply(200, `{"check_runs":[{"id":5,"name":"a","status":"completed","conclusion":"failure","app":{"slug":"github-actions"}}]}`))
	g.on("GET "+repo+"/commits/"+sha+"/status", reply(200, `{"statuses":[]}`))
	g.on("GET "+repo+"/actions/jobs/5/logs", reply(403, `{"message":"Resource not accessible"}`))
	st, err := g.CIStatus(ctx, ref, sha)
	if err != nil || st.State != forge.CIRed || len(st.FailedJobs) != 1 || st.FailedJobs[0].Log != "" {
		t.Errorf("got %+v, %v", st, err)
	}
}

func TestApprove(t *testing.T) {
	g := newGH(t)
	g.on("GET "+prAPI, reply(200, pr(sha)))
	g.on("POST "+prAPI+"/reviews", reply(200, `{"id":99}`))
	if err := g.Approve(ctx, ref, sha); err != nil {
		t.Fatal(err)
	}
	if b := g.body("POST " + prAPI + "/reviews"); b["commit_id"] != sha || b["event"] != "APPROVE" {
		t.Errorf("review body: %v", b)
	}

	t.Run("head already moved", func(t *testing.T) {
		g := newGH(t)
		g.on("GET "+prAPI, reply(200, pr("bbbb")))
		if err := g.Approve(ctx, ref, sha); !errors.Is(err, forge.ErrSHAMismatch) {
			t.Errorf("err = %v", err)
		}
		if g.called("POST "+prAPI+"/reviews") != 0 {
			t.Error("a review was submitted")
		}
	})
	t.Run("head moves during approval", func(t *testing.T) {
		g := newGH(t)
		g.on("GET "+prAPI, seq(pr(sha), pr("bbbb")))
		g.on("POST "+prAPI+"/reviews", reply(200, `{"id":99}`))
		g.on("PUT "+prAPI+"/reviews/99/dismissals", reply(200, `{}`))
		if err := g.Approve(ctx, ref, sha); !errors.Is(err, forge.ErrSHAMismatch) {
			t.Errorf("err = %v", err)
		}
		if g.called("PUT "+prAPI+"/reviews/99/dismissals") != 1 {
			t.Error("the stale approval was not dismissed")
		}
	})
	t.Run("stale approval cannot be dismissed", func(t *testing.T) {
		g := newGH(t)
		g.on("GET "+prAPI, seq(pr(sha), pr("bbbb")))
		g.on("POST "+prAPI+"/reviews", reply(200, `{"id":99}`))
		g.on("PUT "+prAPI+"/reviews/99/dismissals", reply(500, `{"message":"boom"}`))
		err := g.Approve(ctx, ref, sha)
		if err == nil || errors.Is(err, forge.ErrSHAMismatch) || !strings.Contains(err.Error(), "could not be dismissed") {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("own pull request", func(t *testing.T) {
		g := newGH(t)
		g.on("GET "+prAPI, reply(200, pr(sha)))
		g.on("POST "+prAPI+"/reviews", reply(422, `{"message":"Unprocessable Entity","errors":["Can not approve your own pull request"]}`))
		err := g.Approve(ctx, ref, sha)
		if !errors.Is(err, forge.ErrRefused) || errors.Is(err, forge.ErrSHAMismatch) || !strings.Contains(err.Error(), "own pull request") {
			t.Errorf("err = %v", err)
		}
	})
	// A force-push between the check of the head and the review takes the
	// commit out of the pull request, and GitHub answers 422.
	t.Run("head moved before the review was accepted", func(t *testing.T) {
		g := newGH(t)
		g.on("GET "+prAPI, seq(pr(sha), pr("bbbb")))
		g.on("POST "+prAPI+"/reviews", reply(422, `{"message":"Unprocessable Entity"}`))
		err := g.Approve(ctx, ref, sha)
		if !errors.Is(err, forge.ErrSHAMismatch) || errors.Is(err, forge.ErrRefused) {
			t.Errorf("err = %v", err)
		}
	})
	// Which answers to the review POST count as a refusal by GitHub.
	for status, refused := range map[int]bool{401: true, 403: true, 404: true, 500: false} {
		g := newGH(t)
		g.on("GET "+prAPI, reply(200, pr(sha)))
		g.on("POST "+prAPI+"/reviews", reply(status, `{"message":"no"}`))
		err := g.Approve(ctx, ref, sha)
		if err == nil || errors.Is(err, forge.ErrRefused) != refused || errors.Is(err, forge.ErrSHAMismatch) {
			t.Errorf("%d: err = %v, want refused %v", status, err, refused)
		}
	}
	// What GitHub said comes first, before the guess at a cause and without
	// the text of the marker: callers show only the start of the message.
	t.Run("refusal starts with GitHub's message", func(t *testing.T) {
		g := newGH(t)
		g.on("GET "+prAPI, reply(200, pr(sha)))
		g.on("POST "+prAPI+"/reviews", reply(422, `{"message":"Unprocessable Entity","errors":["Can not approve your own pull request"]}`))
		err := g.Approve(ctx, ref, sha)
		var ae *APIError
		if !errors.As(err, &ae) || ae.Status != 422 {
			t.Fatalf("err = %v, want it to wrap the *APIError", err)
		}
		msg := err.Error()
		said, guess := strings.Index(msg, "Can not approve your own pull request"), strings.Index(msg, "for example")
		if said < 0 || guess < said || said > 60 || strings.Contains(msg, forge.ErrRefused.Error()) {
			t.Errorf("err = %q", msg)
		}
	})
	// A rate limit is also a 403, but the same request works later: it is a
	// plain error, not a refusal that a person is asked to look at.
	for name, h := range throttles {
		t.Run(name, func(t *testing.T) {
			g := newGH(t)
			g.on("GET "+prAPI, reply(200, pr(sha)))
			g.on("POST "+prAPI+"/reviews", h)
			err := g.Approve(ctx, ref, sha)
			var ae *APIError
			if !errors.As(err, &ae) || !ae.Throttled || errors.Is(err, forge.ErrRefused) || errors.Is(err, forge.ErrSHAMismatch) {
				t.Errorf("err = %v", err)
			}
		})
	}
	if err := g.Approve(ctx, ref, ""); err == nil {
		t.Error("empty SHA: expected an error")
	}
}

// throttles are the forms in which GitHub reports a rate limit on a write.
var throttles = map[string]http.HandlerFunc{
	"primary rate limit": func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.WriteHeader(403)
		io.WriteString(w, `{"message":"API rate limit exceeded for installation ID 1."}`)
	},
	"secondary rate limit with Retry-After": func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(403)
		io.WriteString(w, `{"message":"You have exceeded a secondary rate limit. Please wait a few minutes before you try again."}`)
	},
	"secondary rate limit without headers": reply(403, `{"message":"You have exceeded a secondary rate limit. Please wait a few minutes before you try again."}`),
	"429":                                  reply(429, `{"message":"Too Many Requests"}`),
}

func TestMerge(t *testing.T) {
	g := newGH(t)
	g.on("PUT "+prAPI+"/merge", reply(200, `{"merged":true}`))
	if err := g.Merge(ctx, ref, sha); err != nil {
		t.Fatal(err)
	}
	if b := g.body("PUT " + prAPI + "/merge"); b["sha"] != sha {
		t.Errorf("merge body: %v", b)
	}
	g.on("PUT "+prAPI+"/merge", reply(409, `{"message":"Head branch was modified. Review and try the merge again."}`))
	if err := g.Merge(ctx, ref, sha); !errors.Is(err, forge.ErrSHAMismatch) || errors.Is(err, forge.ErrRefused) {
		t.Errorf("409: err = %v", err)
	}
	g.on("PUT "+prAPI+"/merge", reply(405, `{"message":"Pull Request is not mergeable"}`))
	if err := g.Merge(ctx, ref, sha); !errors.Is(err, forge.ErrRefused) || errors.Is(err, forge.ErrSHAMismatch) || !strings.Contains(err.Error(), "not mergeable") {
		t.Errorf("405: err = %v", err)
	}
	// Which other answers count as a refusal by GitHub.
	for status, refused := range map[int]bool{401: true, 403: true, 404: true, 422: true, 500: false} {
		g.on("PUT "+prAPI+"/merge", reply(status, `{"message":"no"}`))
		err := g.Merge(ctx, ref, sha)
		if err == nil || errors.Is(err, forge.ErrRefused) != refused || errors.Is(err, forge.ErrSHAMismatch) {
			t.Errorf("%d: err = %v, want refused %v", status, err, refused)
		}
	}
	for name, h := range throttles {
		g.on("PUT "+prAPI+"/merge", h)
		if err := g.Merge(ctx, ref, sha); err == nil || errors.Is(err, forge.ErrRefused) || errors.Is(err, forge.ErrSHAMismatch) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if err := g.Merge(ctx, ref, ""); err == nil {
		t.Error("empty SHA: expected an error")
	}
}

func TestPermissionOf(t *testing.T) {
	g := newGH(t)
	for body, want := range map[string]forge.Permission{
		`{"permission":"admin","role_name":"admin"}`:    forge.PermMaintain,
		`{"permission":"write","role_name":"maintain"}`: forge.PermMaintain,
		`{"permission":"write","role_name":"write"}`:    forge.PermWrite,
		`{"permission":"read","role_name":"triage"}`:    forge.PermRead,
		`{"permission":"none","role_name":""}`:          forge.PermNone,
	} {
		g.on("GET "+repo+"/collaborators/alice/permission", reply(200, body))
		if got, err := g.PermissionOf(ctx, "o/r", "alice"); err != nil || got != want {
			t.Errorf("%s: got %v %v, want %v", body, got, err, want)
		}
	}
	g.on("GET "+repo+"/collaborators/alice/permission", reply(404, `{"message":"Not Found"}`))
	if got, err := g.PermissionOf(ctx, "o/r", "alice"); err != nil || got != forge.PermNone {
		t.Errorf("404: got %v %v", got, err)
	}
}

func TestGitRemote(t *testing.T) {
	c := New("https://github.com", token, nil)
	r, _ := c.GitRemote(ctx, "o/r")
	if r.URL != "https://github.com/o/r.git" || !strings.HasPrefix(r.AuthHeader, "Authorization: Basic ") || strings.Contains(r.AuthHeader, token) {
		t.Errorf("remote: %+v", r)
	}
}

func TestErrorsAndRetries(t *testing.T) {
	g := newGH(t)
	n := 0
	g.on("GET "+prAPI, func(w http.ResponseWriter, _ *http.Request) {
		if n++; n < 3 {
			w.WriteHeader(502)
			return
		}
		io.WriteString(w, pr(sha))
	})
	if _, err := g.GetChange(ctx, ref); err != nil || n != 3 {
		t.Errorf("GET should be retried: n=%d err=%v", n, err)
	}
	g.on("PUT "+prAPI+"/merge", reply(502, ``))
	g.Merge(ctx, ref, sha)
	if g.called("PUT "+prAPI+"/merge") != 1 {
		t.Error("a write was retried")
	}
	g.on("GET "+prAPI, reply(403, `{"message":"bad token `+token+`"}`))
	_, err := g.GetChange(ctx, ref)
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != 403 || strings.Contains(err.Error(), token) {
		t.Errorf("err = %v", err)
	}
}

func TestSelfIsCached(t *testing.T) {
	g := newGH(t)
	for range 2 {
		if s, err := g.Self(ctx); err != nil || s != "bot" {
			t.Fatalf("self = %q %v", s, err)
		}
	}
	if g.called("GET /api/v3/user") != 1 {
		t.Error("Self was not cached")
	}
}

func TestResolveThread(t *testing.T) {
	g := newGH(t)
	g.on("POST /api/graphql", reply(200, `{"data":{"resolveReviewThread":{"thread":{"isResolved":true}}}}`))
	if err := g.ResolveThread(ctx, ref, "PRRT_abc"); err != nil {
		t.Fatal(err)
	}
	body := g.bodies["POST /api/graphql"]
	if q, _ := body["query"].(string); !strings.Contains(q, "resolveReviewThread") {
		t.Errorf("query = %q", q)
	}
	if vars, _ := body["variables"].(map[string]any); vars["id"] != "PRRT_abc" {
		t.Errorf("variables = %v", body["variables"])
	}

	g = newGH(t)
	g.on("POST /api/graphql", reply(200, `{"errors":[{"message":"Could not resolve to a node"}]}`))
	if err := g.ResolveThread(ctx, ref, "nope"); err == nil || !strings.Contains(err.Error(), "Could not resolve") {
		t.Errorf("err = %v", err)
	}
}
