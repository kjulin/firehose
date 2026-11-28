package github

import (
	"os"
	"testing"
)

// TestLive reads a real pull request. It writes nothing. Run it with
// FIREHOSE_LIVE_GITHUB=<pull request URL> and FIREHOSE_GITHUB_TOKEN set.
func TestLive(t *testing.T) {
	raw := os.Getenv("FIREHOSE_LIVE_GITHUB")
	if raw == "" {
		t.Skip("FIREHOSE_LIVE_GITHUB not set")
	}
	base, ref, err := ParseURL(raw)
	if err != nil {
		t.Fatal(err)
	}
	c := New(base, os.Getenv("FIREHOSE_GITHUB_TOKEN"), nil)
	self, err := c.Self(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cr, err := c.GetChange(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("self known=%v state=%s draft=%v conflicts=%v head=%s %s -> %s labels=%v", self != "", cr.State, cr.Draft, cr.HasConflicts, cr.HeadSHA, cr.SourceProject, cr.TargetBranch, cr.Labels)
	cs, err := c.ListComments(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	threads, resolved := map[string]bool{}, 0
	for _, cm := range cs {
		if cm.Resolvable {
			threads[cm.ThreadID] = true
			if cm.Resolved {
				resolved++
			}
		}
	}
	t.Logf("%d comments, %d review threads, %d comments in resolved threads", len(cs), len(threads), resolved)
	ci, err := c.CIStatus(ctx, ref, cr.HeadSHA)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("ci=%s failed=%d", ci.State, len(ci.FailedJobs))
	for _, j := range ci.FailedJobs {
		t.Logf("  %s log bytes=%d", j.Name, len(j.Log))
	}
	p, err := c.PermissionOf(ctx, ref.Project, cr.Author)
	t.Logf("author permission=%v err=%v", p, err)
}
