package classify

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/kjulin/firehose/internal/config"
	"github.com/kjulin/firehose/internal/diff"
)

// FixtureResult is the outcome of one rule fixture. OK means the fixture
// loaded, the tier matched and every expected rule id fired.
type FixtureResult struct {
	Name      string
	Want, Got string
	Fired     []Fired
	OK        bool
	Err       error
}

type fixture struct {
	Name         string        `yaml:"name"`
	Files        []fixtureFile `yaml:"files"`
	Author       string        `yaml:"author"`
	Labels       []string      `yaml:"labels"`
	TargetBranch string        `yaml:"target_branch"`
	Draft        bool          `yaml:"draft"`
	Expect       struct {
		Tier  string   `yaml:"tier"`
		Fired []string `yaml:"fired"`
	} `yaml:"expect"`
}

type fixtureFile struct {
	Path    string `yaml:"path"`
	Added   int    `yaml:"added"`
	Deleted int    `yaml:"deleted"`
	Status  string `yaml:"status"`
	OldPath string `yaml:"old_path"`
}

func (f *fixtureFile) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		*f = fixtureFile{Path: n.Value, Status: "M", Added: 1}
		return nil
	}
	type plain fixtureFile
	if err := n.Decode((*plain)(f)); err != nil {
		return err
	}
	if f.Path == "" {
		return fmt.Errorf("line %d: file without path", n.Line)
	}
	if f.Status == "" {
		f.Status = "M"
	}
	return nil
}

// RunFixtures evaluates the policy's rules against every *.yml and *.yaml
// file in dir, in file name order. Each file is one fixture:
//
//	name: docs only            # optional, defaults to the file name
//	files:                     # the change
//	  - README.md              # shorthand for {path: README.md, status: M, added: 1}
//	  - path: db/new.sql
//	    status: R              # A | M | D | R, default M
//	    old_path: db/old.sql   # for renames
//	    added: 10
//	    deleted: 2
//	author: alice              # merge request metadata, all optional
//	labels: [firehose]
//	target_branch: main
//	draft: false
//	expect:
//	  tier: medium             # required
//	  fired: [rule-id]         # optional: each id must be among the fired rules
//
// A fixture that cannot be loaded or evaluated is reported in its result's
// Err; the returned error is only for dir itself.
func RunFixtures(p *config.RepoPolicy, dir string) ([]FixtureResult, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var results []FixtureResult
	for _, e := range entries {
		if ext := filepath.Ext(e.Name()); e.IsDir() || ext != ".yml" && ext != ".yaml" {
			continue
		}
		results = append(results, runFixture(p, filepath.Join(dir, e.Name())))
	}
	return results, nil
}

func runFixture(p *config.RepoPolicy, file string) FixtureResult {
	data, err := os.ReadFile(file)
	if err != nil {
		return FixtureResult{Name: filepath.Base(file), Err: err}
	}
	return RunFixture(p, file, data)
}

// RunFixture evaluates one fixture given as YAML. file names it in results
// and errors.
func RunFixture(p *config.RepoPolicy, file string, data []byte) FixtureResult {
	res := FixtureResult{Name: filepath.Base(file)}
	var fx fixture
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&fx); err != nil {
		res.Err = fmt.Errorf("%s: %w", file, err)
		return res
	}
	if fx.Name != "" {
		res.Name = fx.Name
	}
	if res.Want = fx.Expect.Tier; p.TierIndex(res.Want) < 0 {
		res.Err = fmt.Errorf("%s: expect.tier %q is not a tier of the policy", file, res.Want)
		return res
	}

	var d diff.Diff
	for _, f := range fx.Files {
		d.Files = append(d.Files, diff.File{Path: f.Path, OldPath: f.OldPath, Status: f.Status, Added: f.Added, Deleted: f.Deleted})
	}
	meta := Meta{Author: fx.Author, Labels: fx.Labels, TargetBranch: fx.TargetBranch, Draft: fx.Draft}
	out, err := Evaluate(p, ComputeFacts(d, meta, p))
	if err != nil {
		res.Err = err
		return res
	}
	res.Got, res.Fired = out.Tier, out.Fired

	var missing []string
	for _, id := range fx.Expect.Fired {
		if !slices.ContainsFunc(out.Fired, func(f Fired) bool { return f.ID == id }) {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		res.Err = errors.New("expected rules did not fire: " + strings.Join(missing, ", "))
	}
	res.OK = res.Err == nil && res.Got == res.Want
	return res
}
