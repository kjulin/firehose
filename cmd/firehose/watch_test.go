package main

import (
	"strings"
	"testing"
)

func TestAnyMergeRequestURL(t *testing.T) {
	tests := []struct {
		kind, repo, want, errHas string
	}{
		{"", "https://github.com/owner/repo", "https://github.com/owner/repo/pull/1", ""},
		{"", "https://github.com/owner/repo/", "https://github.com/owner/repo/pull/1", ""},
		{"", " https://github.com/owner/repo.git ", "https://github.com/owner/repo/pull/1", ""},
		{"", "https://github.example.com/owner/repo", "https://github.example.com/owner/repo/pull/1", ""},
		{"", "https://gitlab.com/group/sub/proj", "https://gitlab.com/group/sub/proj/-/merge_requests/1", ""},
		{"", "https://code.example.com/group/proj", "https://code.example.com/group/proj/-/merge_requests/1", ""},
		// forge.type from the operator config decides when the host does not say.
		{"github", "https://code.example.com/owner/repo", "https://code.example.com/owner/repo/pull/1", ""},
		{"gitlab", "https://github.internal/group/proj", "https://github.internal/group/proj/-/merge_requests/1", ""},
		{"", "owner/repo", "", "not a repository URL"},
		{"", "git@github.com:owner/repo.git", "", "not a repository URL"},
		{"", "https://github.com/owner", "", "no owner and repository"},
		{"", "https://github.com/owner/repo/pull/7", "", "is a merge request, not a repository"},
		{"", "https://gitlab.com/g/p/-/merge_requests/7", "", "is a merge request, not a repository"},
	}
	for _, tt := range tests {
		got, err := anyMergeRequestURL(tt.kind, tt.repo)
		if tt.errHas != "" {
			if err == nil || !strings.Contains(err.Error(), tt.errHas) {
				t.Errorf("%q: err = %v, want %q", tt.repo, err, tt.errHas)
			}
			continue
		}
		if err != nil || got != tt.want {
			t.Errorf("%q (%s): got %q, %v; want %q", tt.repo, tt.kind, got, err, tt.want)
		}
	}
}

func TestActionsRun(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	const base = "https://github.com"
	job := map[string]string{
		"GITHUB_ACTIONS": "true", "GITHUB_RUN_ID": "9001", "GITHUB_REPOSITORY": "o/r", "GITHUB_SERVER_URL": base,
		"GITHUB_WORKFLOW_REF": "o/r/.github/workflows/firehose.yml@refs/heads/main",
	}
	if id, wf := actionsRun(env(job), base, "o/r"); id != 9001 || wf != ".github/workflows/firehose.yml" {
		t.Errorf("in a job: %d %q", id, wf)
	}
	// A pull request in another repository, or on another server, has no
	// checks of this job's run: nothing is taken from the environment.
	if id, wf := actionsRun(env(job), base, "o/app"); id != 0 || wf != "" {
		t.Errorf("foreign repository: %d %q", id, wf)
	}
	if id, wf := actionsRun(env(job), "https://ghe.example.com", "o/r"); id != 0 || wf != "" {
		t.Errorf("foreign server: %d %q", id, wf)
	}
	// Outside Actions nothing is taken from the environment, whatever is set.
	job["GITHUB_ACTIONS"] = ""
	if id, wf := actionsRun(env(job), base, "o/r"); id != 0 || wf != "" {
		t.Errorf("outside Actions: %d %q", id, wf)
	}
	// A workflow reference from another repository (a reusable workflow) is
	// not taken for a path in this one.
	other := map[string]string{"GITHUB_ACTIONS": "true", "GITHUB_RUN_ID": "7", "GITHUB_REPOSITORY": "o/r", "GITHUB_SERVER_URL": base, "GITHUB_WORKFLOW_REF": "org/shared/.github/workflows/x.yml@v1"}
	if id, wf := actionsRun(env(other), base, "o/r"); id != 7 || wf != "" {
		t.Errorf("foreign workflow: %d %q", id, wf)
	}
	if id, wf := actionsRun(env(map[string]string{"GITHUB_ACTIONS": "true", "GITHUB_RUN_ID": "x", "GITHUB_REPOSITORY": "o/r", "GITHUB_SERVER_URL": base}), base, "o/r"); id != 0 || wf != "" {
		t.Errorf("bad run ID: %d %q", id, wf)
	}
}
