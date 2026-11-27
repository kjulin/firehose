// Package classify assigns a risk tier to a change by evaluating the repo
// policy's CEL rules over facts computed from the diff and the merge request.
package classify

import (
	"path"

	"github.com/bmatcuk/doublestar/v4"

	"github.com/kjulin/firehose/internal/config"
	"github.com/kjulin/firehose/internal/diff"
)

// DependencyManifests are the basename patterns (path.Match syntax) behind
// diff.dependencies_changed: dependency manifests, lockfiles and Dockerfiles.
var DependencyManifests = []string{
	// Go
	"go.mod", "go.sum", "go.work", "go.work.sum",
	// JavaScript
	"package.json", "package-lock.json", "npm-shrinkwrap.json", "yarn.lock", "pnpm-lock.yaml",
	"bun.lock", "bun.lockb", "deno.lock",
	// Python
	"requirements*.txt", "constraints*.txt", "pyproject.toml", "setup.py", "setup.cfg",
	"poetry.lock", "uv.lock", "pdm.lock", "Pipfile", "Pipfile.lock",
	// Rust
	"Cargo.toml", "Cargo.lock",
	// Ruby
	"Gemfile", "Gemfile.lock", "*.gemspec",
	// JVM
	"pom.xml", "build.gradle", "build.gradle.kts", "settings.gradle", "settings.gradle.kts",
	"gradle.lockfile", "libs.versions.toml", "build.sbt",
	// PHP
	"composer.json", "composer.lock",
	// .NET
	"*.csproj", "*.fsproj", "*.vbproj", "packages.lock.json", "packages.config", "Directory.Packages.props",
	// Elixir, Swift, Dart
	"mix.exs", "mix.lock", "Package.swift", "Package.resolved", "Podfile", "Podfile.lock",
	"pubspec.yaml", "pubspec.lock",
	// Containers
	"Dockerfile*",
}

// Meta is the merge request metadata rules can see.
type Meta struct {
	Author       string
	Labels       []string
	TargetBranch string
	Draft        bool
}

// Facts is what CEL rules see. The json tags are the CEL names.
type Facts struct {
	Files        []string  `json:"files"` // changed paths, including the old path of a rename
	Diff         DiffFacts `json:"diff"`
	Author       string    `json:"author"`
	Labels       []string  `json:"labels"`
	TargetBranch string    `json:"target_branch"`
	Draft        bool      `json:"draft"`
}

// DiffFacts is the `diff` variable in CEL rules.
type DiffFacts struct {
	LinesAdded          int  `json:"lines_added"`
	LinesDeleted        int  `json:"lines_deleted"`
	LinesChanged        int  `json:"lines_changed"` // added + deleted
	FileCount           int  `json:"file_count"`
	DependenciesChanged bool `json:"dependencies_changed"` // a DependencyManifests file changed
	MigrationsChanged   bool `json:"migrations_changed"`   // a classifier.migrations glob matched
	CIChanged           bool `json:"ci_changed"`           // a ci_files glob matched
}

// ComputeFacts derives the facts for a change.
func ComputeFacts(d diff.Diff, m Meta, p *config.RepoPolicy) Facts {
	paths := d.Paths()
	added, deleted := d.LinesAdded(), d.LinesDeleted()
	_, migrations := matchAny(p.Classifier.Migrations, paths)
	_, ci := matchAny(p.CIFiles, paths)
	return Facts{
		Files: paths,
		Diff: DiffFacts{
			LinesAdded:          added,
			LinesDeleted:        deleted,
			LinesChanged:        added + deleted,
			FileCount:           len(d.Files),
			DependenciesChanged: dependenciesChanged(paths),
			MigrationsChanged:   migrations,
			CIChanged:           ci,
		},
		Author:       m.Author,
		Labels:       m.Labels,
		TargetBranch: m.TargetBranch,
		Draft:        m.Draft,
	}
}

func dependenciesChanged(paths []string) bool {
	for _, p := range paths {
		base := path.Base(p)
		for _, pat := range DependencyManifests {
			if ok, _ := path.Match(pat, base); ok {
				return true
			}
		}
	}
	return false
}

// matchAny returns the first path matching any of the doublestar globs. A
// malformed glob counts as a match (fail safe); Validate rejects those.
func matchAny(globs, paths []string) (string, bool) {
	for _, p := range paths {
		for _, g := range globs {
			if ok, err := doublestar.Match(g, p); ok || err != nil || !doublestar.ValidatePattern(g) {
				return p, true
			}
		}
	}
	return "", false
}
