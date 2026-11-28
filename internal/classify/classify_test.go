package classify

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kjulin/firehose/internal/config"
	"github.com/kjulin/firehose/internal/diff"
)

func policy(t *testing.T, yml string) *config.RepoPolicy {
	t.Helper()
	p, err := config.ParsePolicy([]byte(yml))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

const docPolicy = `
enabled_when: 'labels.exists(l, l == "firehose")'
classifier:
  migrations: ['migrations/**', 'db/migrate/**']
  rules:
    - id: protected-paths
      tier: critical
      when: 'files.exists(f, f.matches("^(\\.firehose\\.yml|\\.firehose/|\\.gitlab-ci\\.yml)"))'
      reason: "Pipeline policy or CI definition touched"
    - id: large-diff
      tier: high
      when: 'diff.lines_changed > 500'
    - id: sql
      tier: high
      when: 'files.exists(f, glob(f, "src/**/*.sql"))'
      reason: "SQL changed"
    - id: dependency-change
      tier: medium
      when: 'diff.dependencies_changed'
    - id: migrations
      tier: medium
      when: 'diff.migrations_changed || diff.ci_changed'
    - id: default
      tier: low
      when: 'true'
`

// noRules is a policy with only defaults.
const noRules = "classifier: {}"

func files(paths ...string) diff.Diff {
	var d diff.Diff
	for _, p := range paths {
		d.Files = append(d.Files, diff.File{Path: p, Status: "M", Added: 1})
	}
	return d
}

func TestComputeFacts(t *testing.T) {
	p := policy(t, docPolicy)
	d := diff.Diff{Files: []diff.File{
		{Path: "src/a.go", Status: "M", Added: 10, Deleted: 3},
		{Path: "docs/new.md", OldPath: "docs/old.md", Status: "R", Added: 1},
		{Path: "img.png", Status: "A", Binary: true},
	}}
	m := Meta{Author: "alice", Labels: []string{"firehose"}, TargetBranch: "main", Draft: true}
	got := ComputeFacts(d, m, p)
	want := Facts{
		Files:  []string{"src/a.go", "docs/new.md", "docs/old.md", "img.png"},
		Diff:   DiffFacts{LinesAdded: 11, LinesDeleted: 3, LinesChanged: 14, FileCount: 3},
		Author: "alice", Labels: []string{"firehose"}, TargetBranch: "main", Draft: true,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}

	flags := []struct {
		path          string
		deps, mig, ci bool
	}{
		{path: "src/a.go"},
		{path: "go.mod", deps: true},
		{path: "services/api/package-lock.json", deps: true},
		{path: "requirements-dev.txt", deps: true},
		{path: "app/App.csproj", deps: true},
		{path: "docker/Dockerfile.prod", deps: true},
		{path: "docs/go.mod.md"},
		{path: "migrations/001_init.sql", mig: true},
		{path: "db/migrate/2026/x.rb", mig: true},
		{path: "src/migrations/x.sql"},
		{path: ".gitlab-ci.yml", ci: true},
		{path: ".gitlab/ci/build.yml", ci: true},
		{path: ".github/workflows/test.yml", ci: true},
		{path: "ci/.gitlab-ci.yml"},
	}
	for _, tc := range flags {
		f := ComputeFacts(files(tc.path), Meta{}, p).Diff
		if f.DependenciesChanged != tc.deps || f.MigrationsChanged != tc.mig || f.CIChanged != tc.ci {
			t.Errorf("%s: deps=%v migrations=%v ci=%v", tc.path, f.DependenciesChanged, f.MigrationsChanged, f.CIChanged)
		}
	}

	// The old path of a rename counts.
	moved := diff.Diff{Files: []diff.File{{Path: "old/001.sql", OldPath: "migrations/001.sql", Status: "R"}}}
	if !ComputeFacts(moved, Meta{}, p).Diff.MigrationsChanged {
		t.Error("rename out of migrations/: migrations_changed is false")
	}
}

func ids(fired []Fired) []string {
	var out []string
	for _, f := range fired {
		out = append(out, f.ID)
	}
	return out
}

func TestEvaluate(t *testing.T) {
	big := diff.Diff{Files: []diff.File{{Path: "src/a.go", Status: "M", Added: 400, Deleted: 101}}}
	tests := []struct {
		name   string
		policy string
		diff   diff.Diff
		meta   Meta
		tier   string
		fired  []string
	}{
		{"default only", docPolicy, files("src/a.go"), Meta{}, "low", []string{"default"}},
		{"highest wins", docPolicy, append2(big, "go.mod"), Meta{}, "high", []string{"large-diff", "dependency-change", "default"}},
		{"boundary not exceeded", docPolicy, diff.Diff{Files: []diff.File{{Path: "a", Added: 500}}}, Meta{}, "low", []string{"default"}},
		{"glob function", docPolicy, files("src/db/q/x.sql"), Meta{}, "high", []string{"sql", "default"}},
		{"glob function no match", docPolicy, files("lib/x.sql"), Meta{}, "low", []string{"default"}},
		{"migrations fact", docPolicy, files("migrations/1.sql"), Meta{}, "medium", []string{"migrations", "default"}},
		{"protected policy file", docPolicy, files(".firehose.yml"), Meta{}, "critical",
			[]string{ProtectedPathsID, "protected-paths", "default"}},
		{"protected policy dir", noRules, files(".firehose/reviewer.md"), Meta{}, "critical", []string{ProtectedPathsID}},
		{"protected ci file", docPolicy, files(".github/workflows/ci.yml"), Meta{}, "critical",
			[]string{ProtectedPathsID, "migrations", "default"}},
		{"protected custom ci_files", "ci_files: ['build/*.jenkins']\nclassifier: {rules: [{id: d, tier: low, when: 'true'}]}",
			files("build/main.jenkins"), Meta{}, "critical", []string{ProtectedPathsID, "d"}},
		{"protected rename old path", docPolicy,
			diff.Diff{Files: []diff.File{{Path: "ci.yml", OldPath: ".gitlab-ci.yml", Status: "R"}}}, Meta{}, "critical",
			[]string{ProtectedPathsID, "protected-paths", "migrations", "default"}},
		{"not protected", docPolicy, files("docs/.firehose.yml.md", "firehose/x"), Meta{}, "low", []string{"default"}},
		{"no rules", noRules, files("a.go"), Meta{}, "critical", []string{NoRuleMatchedID}},
		{"no rule matched", "classifier: {rules: [{id: big, tier: high, when: 'diff.file_count > 10'}]}",
			files("a.go"), Meta{}, "critical", []string{NoRuleMatchedID}},
		{"eval error", "classifier: {rules: [{id: bad, tier: low, when: 'labels[3] == \"x\"'}, {id: d, tier: low, when: 'true'}]}",
			files("a.go"), Meta{}, "critical", []string{"bad", "d"}},
		{"eval error division", "classifier: {rules: [{id: div, tier: low, when: '10 / diff.lines_deleted > 1'}]}",
			files("a.go"), Meta{}, "critical", []string{"div"}},
		{"eval error bad glob", "classifier: {rules: [{id: g, tier: low, when: 'glob(author, \"[\")'}]}",
			files("a.go"), Meta{Author: "a"}, "critical", []string{"g"}},
		{"metadata", `classifier: {rules: [{id: m, tier: medium, when: 'author == "bot" && "x" in labels && target_branch.startsWith("release/") && !draft'}, {id: d, tier: low, when: 'true'}]}`,
			files("a.go"), Meta{Author: "bot", Labels: []string{"x"}, TargetBranch: "release/1"}, "medium", []string{"m", "d"}},
		{"all docs", "classifier: {rules: [{id: docs, tier: low, when: 'files.all(f, f.endsWith(\".md\"))'}, {id: code, tier: high, when: '!files.all(f, f.endsWith(\".md\"))'}]}",
			files("a.md", "b/c.md"), Meta{}, "low", []string{"docs"}},
		{"rule order within a tier", "classifier: {rules: [{id: l, tier: low, when: 'true'}, {id: h2, tier: high, when: 'true'}, {id: h1, tier: high, when: 'true'}]}",
			files("a.go"), Meta{}, "high", []string{"h2", "h1", "l"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := policy(t, tc.policy)
			out, err := Evaluate(p, ComputeFacts(tc.diff, tc.meta, p))
			if err != nil {
				t.Fatal(err)
			}
			if out.Tier != tc.tier || !reflect.DeepEqual(ids(out.Fired), tc.fired) {
				t.Errorf("got %s %v, want %s %v", out.Tier, ids(out.Fired), tc.tier, tc.fired)
			}
			if out.Fired[0].Tier != out.Tier {
				t.Errorf("first fired entry has tier %s, outcome %s", out.Fired[0].Tier, out.Tier)
			}
			for _, f := range out.Fired {
				if f.Reason == "" {
					t.Errorf("%s: empty reason", f.ID)
				}
			}
		})
	}
}

func append2(d diff.Diff, paths ...string) diff.Diff {
	return diff.Diff{Files: append(d.Files, files(paths...).Files...)}
}

func TestEvaluateReasons(t *testing.T) {
	p := policy(t, docPolicy)
	out, err := Evaluate(p, ComputeFacts(files(".firehose.yml"), Meta{}, p))
	if err != nil {
		t.Fatal(err)
	}
	want := []Fired{
		{ProtectedPathsID, "critical", "protected path changed: .firehose.yml"},
		{"protected-paths", "critical", "Pipeline policy or CI definition touched"},
		{"default", "low", "true"}, // no reason given: the expression
	}
	if !reflect.DeepEqual(out.Fired, want) {
		t.Errorf("got  %+v\nwant %+v", out.Fired, want)
	}
}

func TestEvaluateInvalidPolicy(t *testing.T) {
	for name, p := range map[string]*config.RepoPolicy{
		"no tiers":      {},
		"compile error": {Tiers: []string{"low"}, Classifier: config.Classifier{Rules: []config.Rule{{ID: "r", Tier: "low", When: "nope"}}}},
		"unknown tier":  {Tiers: []string{"low"}, Classifier: config.Classifier{Rules: []config.Rule{{ID: "r", Tier: "x", When: "true"}}}},
	} {
		if _, err := Evaluate(p, Facts{}); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

func TestEnabled(t *testing.T) {
	tests := []struct {
		expr    string
		labels  []string
		want    bool
		wantErr bool
	}{
		{"", nil, true, false},
		{`labels.exists(l, l == "firehose")`, []string{"a", "firehose"}, true, false},
		{`labels.exists(l, l == "firehose")`, nil, false, false},
		{`!draft && target_branch == "main"`, nil, false, false},
		{`labels[0] == "x"`, nil, false, true},  // evaluation error
		{`lables.size() > 0`, nil, false, true}, // compile error
		{`author`, nil, false, true},            // not boolean
	}
	for _, tc := range tests {
		got, err := Enabled(&config.RepoPolicy{EnabledWhen: tc.expr}, Facts{Labels: tc.labels})
		if got != tc.want || (err != nil) != tc.wantErr {
			t.Errorf("%q: got %v, %v", tc.expr, got, err)
		}
	}
}

func TestValidate(t *testing.T) {
	if err := Validate(policy(t, docPolicy)); err != nil {
		t.Errorf("doc policy: %v", err)
	}
	if err := Validate(policy(t, noRules)); err != nil {
		t.Errorf("empty policy: %v", err)
	}

	tests := []struct {
		name, when, want string
	}{
		{"unknown diff field", "diff.lines_chnaged > 5", "lines_chnaged"},
		{"unknown variable", "file.size() > 0", "file"},
		{"syntax", "diff.file_count >", "Syntax error"},
		{"not boolean", "diff.lines_added + 1", "boolean"},
		{"string result", "author", "boolean"},
		{"type mismatch", `diff.file_count == "3"`, "no matching overload"},
		{"glob arity", `glob("a")`, "glob"},
		{"files not list of int", "files.exists(f, f > 3)", "no matching overload"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := &config.RepoPolicy{Tiers: []string{"low"}}
			p.Classifier.Rules = []config.Rule{{ID: "ok", Tier: "low", When: "true"}, {ID: "the-rule", Tier: "low", When: tc.when}}
			err := Validate(p)
			if err == nil {
				t.Fatal("want error")
			}
			if !strings.Contains(err.Error(), "classifier.rules[the-rule]") || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not name the rule or mention %q", err, tc.want)
			}
			if strings.Contains(err.Error(), "rules[ok]") {
				t.Errorf("error %q blames the valid rule", err)
			}
		})
	}

	t.Run("all errors joined", func(t *testing.T) {
		p := &config.RepoPolicy{Tiers: []string{"low"}, EnabledWhen: "labels.size()", CIFiles: []string{"ci/[.yml"}}
		p.Classifier.Migrations = []string{"db/{a"}
		p.Classifier.Rules = []config.Rule{{ID: "one", Tier: "low", When: "1"}, {ID: "two", Tier: "low", When: "x"}}
		err := Validate(p)
		if err == nil {
			t.Fatal("want error")
		}
		for _, want := range []string{"enabled_when:", "classifier.rules[one]", "classifier.rules[two]", "ci_files:", "classifier.migrations:"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q lacks %q", err, want)
			}
		}
	})
}

func TestRunFixtures(t *testing.T) {
	p := policy(t, docPolicy)
	dir := t.TempDir()
	for name, content := range map[string]string{
		"01-docs.yml": "files: [README.md]\nexpect: {tier: low, fired: [default]}\n",
		"02-full.yaml": `
name: big rename with deps
files:
  - go.mod
  - {path: src/new.go, old_path: src/old.go, status: R, added: 400, deleted: 200}
author: alice
labels: [firehose]
target_branch: main
draft: true
expect:
  tier: high
  fired: [large-diff, dependency-change]
`,
		"03-wrong-tier.yml":   "files: [go.sum]\nexpect: {tier: low}\n",
		"04-missing-rule.yml": "files: [a.go]\nexpect: {tier: low, fired: [large-diff, default, sql]}\n",
		"05-protected.yml":    "files: [{path: x.yml, old_path: .firehose/x.yml, status: R}]\nexpect: {tier: critical, fired: [firehose-protected-paths]}\n",
		"06-bad-yaml.yml":     "files: {\n",
		"07-unknown-key.yml":  "file: [a]\nexpect: {tier: low}\n",
		"08-no-expect.yml":    "files: [a]\n",
		"09-unknown-tier.yml": "files: [a]\nexpect: {tier: extreme}\n",
		"10-no-path.yml":      "files: [{added: 3}]\nexpect: {tier: low}\n",
		"notes.txt":           "not a fixture",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "sub.yml"), 0o755); err != nil {
		t.Fatal(err)
	}

	res, err := RunFixtures(p, dir)
	if err != nil {
		t.Fatal(err)
	}
	want := []struct {
		name, want, got string
		ok, err         bool
	}{
		{"01-docs.yml", "low", "low", true, false},
		{"big rename with deps", "high", "high", true, false},
		{"03-wrong-tier.yml", "low", "medium", false, false},
		{"04-missing-rule.yml", "low", "low", false, true},
		{"05-protected.yml", "critical", "critical", true, false},
		{"06-bad-yaml.yml", "", "", false, true},
		{"07-unknown-key.yml", "", "", false, true},
		{"08-no-expect.yml", "", "", false, true},
		{"09-unknown-tier.yml", "extreme", "", false, true},
		{"10-no-path.yml", "", "", false, true},
	}
	if len(res) != len(want) {
		t.Fatalf("got %d results, want %d: %+v", len(res), len(want), res)
	}
	for i, w := range want {
		r := res[i]
		if r.Name != w.name || r.Want != w.want || r.Got != w.got || r.OK != w.ok || (r.Err != nil) != w.err {
			t.Errorf("result %d: got %+v, want %+v", i, r, w)
		}
	}
	if err := res[3].Err; err == nil || !strings.Contains(err.Error(), "large-diff, sql") {
		t.Errorf("missing-rule error = %v", err)
	}
	if len(res[1].Fired) == 0 {
		t.Error("fired rules not reported")
	}

	if _, err := RunFixtures(p, filepath.Join(dir, "nope")); err == nil {
		t.Error("missing dir: want error")
	}
}

// An expression that would take forever is cut off by the cost limit and
// fails safe to the top tier.
func TestEvaluateCostLimit(t *testing.T) {
	p := &config.RepoPolicy{Tiers: []string{"low", "high"}, Classifier: config.Classifier{Rules: []config.Rule{
		{ID: "slow", Tier: "low", When: `files.exists(a, files.exists(b, files.exists(c, glob(a, b + c + "x"))))`},
		{ID: "default", Tier: "low", When: "true"},
	}}}
	var f Facts
	for i := range 2000 {
		f.Files = append(f.Files, fmt.Sprintf("dir/file%d.go", i))
	}
	start := time.Now()
	out, err := Evaluate(p, f)
	if err != nil {
		t.Fatal(err)
	}
	if out.Tier != "high" || !slices.ContainsFunc(out.Fired, func(x Fired) bool { return x.ID == "slow" && x.Tier == "high" }) {
		t.Errorf("outcome %+v, want the slow rule to fail safe to high", out)
	}
	if d := time.Since(start); d > EvalTimeout {
		t.Errorf("took %s", d)
	}
}
