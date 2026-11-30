package core

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kjulin/firehose/internal/forge"
	"github.com/kjulin/firehose/internal/runner"
	fakerunner "github.com/kjulin/firehose/internal/runner/fake"
)

// readWork decodes a file of the work directory as an agent finds it.
func readWork(t *testing.T, task runner.Task, name string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(task.Dir, "work", name))
	if err != nil {
		t.Fatalf("work/%s: %v", name, err)
	}
	var v map[string]any
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("work/%s: %v\n%s", name, err, b)
	}
	return v
}

func workFiles(t *testing.T, task runner.Task) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(task.Dir, "work"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// Each stage finds the files of the stages before it, and nothing else.
func TestStagesPassResultsOnThroughTheWorkDirectory(t *testing.T) {
	e := newEnv(t, nil)
	e.forge.AddComment("alice", "Looks good.\n<!-- firehose:v1:status:abc {} -->")
	seen := map[runner.Role][]string{}
	look := func(out map[string]any, check func(runner.Task)) fakerunner.Response {
		return fakerunner.Response{Output: out, Do: func(task runner.Task) error {
			seen[task.Role] = workFiles(t, task)
			if check != nil {
				check(task)
			}
			return nil
		}}
	}
	e.runner.Script[runner.RoleReviewer] = []fakerunner.Response{look(
		map[string]any{"resolved": []string{}, "summary": "one issue", "findings": []any{
			map[string]any{"file": "src/a.txt", "line": 2, "severity": "minor", "title": "Wrong", "body": "It is wrong."},
		}},
		func(task runner.Task) {
			mr := readWork(t, task, "mr.json")
			if mr["title"] != "Change" || mr["author"] != "alice" || mr["head_sha"] != e.head || mr["firehose_account"] != "firehose-bot" {
				t.Errorf("mr.json = %v", mr)
			}
			if cl := readWork(t, task, "classify.json"); cl["tier"] != "low" {
				t.Errorf("classify.json = %v", cl)
			}
			// Firehose's own markers are not passed on to agents.
			b, _ := os.ReadFile(filepath.Join(task.Dir, "work", "comments.json"))
			if !strings.Contains(string(b), "Looks good.") || strings.Contains(string(b), "firehose:v1") {
				t.Errorf("comments.json:\n%s", b)
			}
		})}
	e.steward(look(map[string]any{"move": "fix", "summary": "fixed", "commit_message": "Fix it"},
		func(task runner.Task) {
			if ap := readWork(t, task, "approve.json"); ap["approver_verdict"] != "reject" || ap["approved"] != false || len(ap["reasons"].([]any)) != 1 {
				t.Errorf("approve.json = %v", ap)
			}
			write(t, filepath.Join(task.Dir, "repo", "src/a.txt"), "one\ntwo\nthree\n")
		}))
	e.runner.Script[runner.RoleApprover] = []fakerunner.Response{look(
		map[string]any{"verdict": "reject", "reasons": []string{"src/a.txt:2 is wrong"}},
		func(task runner.Task) {
			if rev := readWork(t, task, "review.json"); rev["summary"] != "one issue" || len(rev["findings"].([]any)) != 1 {
				t.Errorf("review.json = %v", rev)
			}
			if ci := readWork(t, task, "ci.json"); ci["state"] != "green" {
				t.Errorf("ci.json = %v", ci)
			}
			if pol := readWork(t, task, "policy.json"); pol["highest_tier_firehose_may_approve"] != "medium" || pol["steward_fix_rounds_allowed"] != float64(2) {
				t.Errorf("policy.json = %v", pol)
			}
		})}
	e.mustRun(Pushed)

	first := []string{"ci.json", "classify.json", "comments.json", "diff.patch", "mr.json", "policy.json"}
	want := map[runner.Role][]string{
		runner.RoleReviewer: first,
		runner.RoleApprover: append(slices.Clone(first), "review.json", "spend.json"),
		runner.RoleSteward:  append(slices.Clone(first), "review.json", "spend.json", "approve.json"),
	}
	for role, files := range want {
		slices.Sort(files)
		if !slices.Equal(seen[role], files) {
			t.Errorf("%s found %v, want %v", role, seen[role], files)
		}
	}
	// The files were named to the agent.
	for _, c := range e.runner.Calls {
		if c.Role == runner.RoleApprover && !strings.Contains(c.Prompt, "- Files present: work/ci.json, work/classify.json,") {
			t.Errorf("approver prompt does not list the files:\n%s", c.Prompt[len(c.Prompt)-500:])
		}
	}
}

// Nothing but firehose may write the work directory. An agent that manages
// to anyway does not change what the later stages believe: the run stops.
func TestAChangedWorkDirectoryStopsTheRun(t *testing.T) {
	tamper := map[string]func(dir string) error{
		"a stage file is changed": func(dir string) error {
			// The steward tries to drop the findings of the review.
			return os.WriteFile(filepath.Join(dir, "review.json"), []byte(`{"summary":"fine","findings":[],"resolved_threads":[]}`), 0o600)
		},
		"the tier is lowered": func(dir string) error {
			b, err := os.ReadFile(filepath.Join(dir, "classify.json"))
			if err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(dir, "classify.json"), []byte(strings.Replace(string(b), `"tier": "high"`, `"tier": "low"`, 1)), 0o600)
		},
		"a file is removed": func(dir string) error { return os.Remove(filepath.Join(dir, "ci.json")) },
		"a file is replaced by a link": func(dir string) error {
			if err := os.Remove(filepath.Join(dir, "mr.json")); err != nil {
				return err
			}
			return os.Symlink(filepath.Join(dir, "diff.patch"), filepath.Join(dir, "mr.json"))
		},
	}
	for name, change := range tamper {
		t.Run(name, func(t *testing.T) {
			// More than 100 changed lines: tier high, above the approve ceiling.
			e := newEnv(t, func(dir string) { write(t, filepath.Join(dir, "src/a.txt"), strings.Repeat("line\n", 150)) })
			e.runner.Script[runner.RoleReviewer] = []fakerunner.Response{{Output: map[string]any{"resolved": []string{}, "summary": "bad", "findings": []any{
				map[string]any{"file": "src/a.txt", "line": 2, "severity": "major", "title": "Wrong", "body": "It is wrong."},
			}}}}
			e.steward(fakerunner.Response{
				Output: map[string]any{"move": "fix", "summary": "fixed", "commit_message": "Fix it"},
				Do: func(task runner.Task) error {
					write(t, filepath.Join(task.Dir, "repo", "src/a.txt"), "fixed\n")
					return change(filepath.Join(task.Dir, "work"))
				},
			})
			_, err := e.run()
			if err == nil || !(strings.Contains(err.Error(), "after firehose wrote it") || strings.Contains(err.Error(), "not written by firehose") || strings.Contains(err.Error(), "cannot be read back")) {
				t.Fatalf("err = %v", err)
			}
			if len(e.forge.Approved)+len(e.forge.Merged) != 0 || git(t, e.remote, "rev-parse", "refs/heads/feature") != e.head {
				t.Fatal("the run went on after the work directory was changed")
			}
			// What is on the merge request is what firehose recorded before.
			for _, c := range e.forge.Comments {
				if st, ok := parseMarker(c.Body); ok && (st.Tier != "high" || st.Review == nil || len(st.Review.Findings) != 1) {
					t.Errorf("recorded state: tier %q, review %+v", st.Tier, st.Review)
				}
			}
		})
	}
}

func TestWorkdir(t *testing.T) {
	e := newEnv(t, nil)
	d := e.deps
	repo, err := d.Workspace.Open(t.Context(), project, e.forge.Remote)
	if err != nil {
		t.Fatal(err)
	}
	run, err := repo.NewRun(t.Context(), e.head)
	if err != nil {
		t.Fatal(err)
	}
	defer run.Close(false)
	w := newWorkdir(run)

	type rec struct {
		A string `json:"a"`
	}
	var got rec
	if ok, err := w.get("x.json", &got); ok || err != nil {
		t.Fatalf("get of a file nobody wrote: %v, %v", ok, err)
	}
	if err := w.must("x.json", &got); err == nil || !strings.Contains(err.Error(), "has not run") {
		t.Fatalf("must of a file nobody wrote: %v", err)
	}
	if err := w.put("x.json", rec{A: "<b> & c"}); err != nil {
		t.Fatal(err)
	}
	if err := w.put("note.txt", "plain\n"); err != nil {
		t.Fatal(err)
	}
	if ok, err := w.get("x.json", &got); !ok || err != nil || got.A != "<b> & c" {
		t.Fatalf("get: %v, %v, %+v", ok, err, got)
	}
	// Written for agents to read: no HTML escaping.
	if b, _, _ := w.raw("x.json"); !strings.Contains(string(b), `"<b> & c"`) {
		t.Errorf("x.json = %s", b)
	}
	if b, ok, err := w.raw("note.txt"); !ok || err != nil || string(b) != "plain\n" {
		t.Errorf("raw: %q, %v, %v", b, ok, err)
	}
	if !slices.Equal(w.names(), []string{"note.txt", "x.json"}) || !w.has("x.json") || w.has("y.json") {
		t.Errorf("names = %v", w.names())
	}
	if err := w.verify(); err != nil {
		t.Fatal(err)
	}
	// Overwriting through put is a new version, not a change behind firehose's back.
	if err := w.put("x.json", rec{A: "second"}); err != nil {
		t.Fatal(err)
	}
	if err := w.verify(); err != nil {
		t.Fatal(err)
	}
	if err := w.drop("note.txt"); err != nil || w.has("note.txt") {
		t.Fatalf("drop: %v", err)
	}
	if err := w.verify(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(run.Work, "x.json"), []byte(`{"a":"third"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := w.get("x.json", &got); err == nil || !strings.Contains(err.Error(), "changed after firehose wrote it") {
		t.Fatalf("get of a changed file: %v", err)
	}
	if err := w.verify(); err == nil {
		t.Fatal("verify passed on a changed file")
	}
}

// The approval gate counts unresolved threads from comments.json, so a
// thread must stay in it even when its opening note has no text left.
func TestAThreadWithNoTextStaysInTheComments(t *testing.T) {
	in := []forge.Comment{
		{ID: "1", ThreadID: "t1", Author: "ann", Resolvable: true, Body: ""},
		{ID: "2", ThreadID: "t1", Author: "bot", Resolvable: true, Body: "reply"},
		{ID: "3", Author: "bot", Body: "<!-- firehose:v1:status:abc {} -->"},
		{ID: "4", Author: "sys", System: true, Body: "added a label"},
	}
	recs := newCommentRecs(in, "bot")
	if len(recs) != 2 {
		t.Fatalf("got %d comments, want the two of the thread: %+v", len(recs), recs)
	}
	open := unresolvedHumanThreads(forgeComments(recs), "bot")
	if len(open) != 1 || open[0].Author != "ann" {
		t.Fatalf("the thread ann opened must count as unresolved, got %+v", open)
	}
}

// A file in the work directory that firehose did not write is removed before
// anything can take it for a result, and the run goes on: tools the steward
// runs leave their own files where its shell stood.
func TestAStrayFileInTheWorkDirectoryIsRemoved(t *testing.T) {
	e := newEnv(t, nil)
	var dir string
	e.steward(fakerunner.Response{
		Output: map[string]any{"move": "fix", "summary": "fixed", "commit_message": "Fix it"},
		Do: func(task runner.Task) error {
			dir = filepath.Join(task.Dir, "work")
			write(t, filepath.Join(task.Dir, "repo", "src/a.txt"), "fixed\n")
			write(t, filepath.Join(dir, ".tool", "state"), "x")
			return os.WriteFile(filepath.Join(dir, "extra.json"), []byte(`{"verdict":"approve"}`), 0o600)
		},
	})
	e.mustRun(Pushed)
	if lines := strings.Join(e.log.Lines(), "\n"); !strings.Contains(lines, "removed work/extra.json") || !strings.Contains(lines, "removed work/.tool") {
		t.Fatalf("log:\n%s", lines)
	}
	if len(e.forge.Approved) != 0 {
		t.Fatal("a planted verdict was believed")
	}
}
