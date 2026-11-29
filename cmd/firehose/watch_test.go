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
