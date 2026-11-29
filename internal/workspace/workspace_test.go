package workspace

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kjulin/firehose/internal/forge"
)

// fixture is a bare "remote" plus a seed clone used to add commits to it.
type fixture struct {
	t      *testing.T
	seed   string
	remote forge.GitRemote
	mgr    *Manager
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	f := &fixture{t: t, seed: filepath.Join(dir, "seed"), mgr: &Manager{StateDir: filepath.Join(dir, "state")}}
	bare := filepath.Join(dir, "remote.git")
	f.remote = forge.GitRemote{URL: "file://" + bare}
	f.git(dir, "init", "-q", "--bare", "-b", "main", bare)
	f.git(dir, "init", "-q", "-b", "main", f.seed)
	f.git(f.seed, "remote", "add", "origin", bare)
	f.write("a.txt", "one\n")
	f.write("b.txt", "bee\n")
	f.write("old.txt", "rename me\nplease\n")
	f.write(".gitignore", "*.log\n")
	f.commit("initial")
	return f
}

func (f *fixture) git(dir string, args ...string) string {
	f.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (f *fixture) write(name, content string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.seed, name), []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

// commit commits everything in the seed, pushes main and returns the SHA.
func (f *fixture) commit(msg string) string {
	f.t.Helper()
	f.git(f.seed, "add", "-A")
	f.git(f.seed, "commit", "-q", "-m", msg)
	f.git(f.seed, "push", "-q", "origin", "HEAD:refs/heads/main")
	return f.git(f.seed, "rev-parse", "HEAD")
}

func (f *fixture) open() *Repo {
	f.t.Helper()
	r, err := f.mgr.Open(context.Background(), "group/proj", f.remote)
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

func (f *fixture) run(r *Repo, sha string) *Run {
	f.t.Helper()
	w, err := r.NewRun(context.Background(), sha)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { w.Close(false) })
	// Run paths go into the steward's sandbox rules, which reject these.
	if name := filepath.Base(w.Root); strings.ContainsAny(name, "*?[]{}()!%") {
		f.t.Fatalf("run directory %q contains pattern characters", name)
	}
	return w
}

func put(t *testing.T, w *Run, name, content string) {
	t.Helper()
	p := filepath.Join(w.Worktree, name)
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestOpenFetchResolve(t *testing.T) {
	f, ctx := newFixture(t), context.Background()
	first := f.git(f.seed, "rev-parse", "HEAD")
	r := f.open()
	if r.GitDir != filepath.Join(f.mgr.StateDir, "mirrors", "group!proj.git") {
		t.Errorf("GitDir = %s", r.GitDir)
	}
	for _, rev := range []string{"main", "refs/heads/main", first} {
		if sha, err := r.Resolve(ctx, rev); err != nil || sha != first {
			t.Errorf("Resolve(%q) = %q, %v", rev, sha, err)
		}
	}
	if _, err := r.Resolve(ctx, "--all"); err == nil {
		t.Error("Resolve accepted an option")
	}

	f.write("a.txt", "two\n")
	second := f.commit("second")
	if r.Has(ctx, second) {
		t.Error("Has(second) before fetch")
	}
	r = f.open()
	if sha, _ := r.Resolve(ctx, "main"); sha != second || !r.Has(ctx, second) {
		t.Errorf("after second Open main = %q, want %q", sha, second)
	}
	if r.Has(ctx, strings.Repeat("0", 40)) {
		t.Error("Has(zero sha)")
	}

	// Branches deleted on the remote are pruned.
	f.git(f.seed, "push", "-q", "origin", "HEAD:refs/heads/gone")
	if _, err := f.open().Resolve(ctx, "gone"); err != nil {
		t.Fatal(err)
	}
	f.git(f.seed, "push", "-q", "origin", ":refs/heads/gone")
	if _, err := f.open().Resolve(ctx, "refs/heads/gone"); err == nil {
		t.Error("deleted branch not pruned")
	}
}

func TestOpenRejectsCredentialURL(t *testing.T) {
	m := &Manager{StateDir: t.TempDir()}
	for _, u := range []string{"https://user:pw@example.com/x.git", "https://token@example.com/x.git", "--upload-pack=x", ""} {
		if _, err := m.Open(context.Background(), "p", forge.GitRemote{URL: u}); err == nil {
			t.Errorf("Open accepted URL %q", u)
		}
	}
}

func TestReadFile(t *testing.T) {
	f, ctx := newFixture(t), context.Background()
	r := f.open()
	if data, err := r.ReadFile(ctx, "main", "a.txt"); err != nil || string(data) != "one\n" {
		t.Errorf("ReadFile = %q, %v", data, err)
	}
	if _, err := r.ReadFile(ctx, "main", "missing.txt"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing file: err = %v, want fs.ErrNotExist", err)
	}
	if _, err := r.ReadFile(ctx, "nosuchbranch", "a.txt"); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Errorf("bad rev: err = %v", err)
	}
}

func TestMergeBasePatchCountTrailer(t *testing.T) {
	f, ctx := newFixture(t), context.Background()
	base := f.git(f.seed, "rev-parse", "HEAD")
	f.git(f.seed, "checkout", "-q", "-b", "feature")
	f.write("a.txt", "feature\n")
	f.git(f.seed, "commit", "-q", "-am", "fix one\n\nFirehose-Steward: 1")
	f.write("a.txt", "feature 2\n")
	f.git(f.seed, "commit", "-q", "-am", "plain\n\nmentions Firehose-Steward: in the body\n\nOther: x")
	f.write("a.txt", "feature 3\n")
	f.git(f.seed, "commit", "-q", "-am", "fix two\n\nReviewed-by: x\nFirehose-Steward: 2")
	f.git(f.seed, "push", "-q", "origin", "feature")
	f.git(f.seed, "checkout", "-q", "main")
	f.write("b.txt", "main moved\n")
	f.commit("main moves")

	r := f.open()
	if mb, err := r.MergeBase(ctx, "main", "feature"); err != nil || mb != base {
		t.Errorf("MergeBase = %q, %v; want %q", mb, err, base)
	}
	if n, err := r.CountTrailer(ctx, base, "feature", "Firehose-Steward"); err != nil || n != 2 {
		t.Errorf("CountTrailer = %d, %v; want 2", n, err)
	}
	if n, err := r.CountTrailer(ctx, "feature", "feature", "Firehose-Steward:"); err != nil || n != 0 {
		t.Errorf("CountTrailer(empty range) = %d, %v", n, err)
	}
	if _, err := r.CountTrailer(ctx, base, "feature", "bad,key)"); err == nil {
		t.Error("CountTrailer accepted a bad key")
	}

	patch, err := r.Patch(ctx, base, "feature")
	if err != nil || !strings.Contains(string(patch), "+feature 3") || !strings.Contains(string(patch), "--- a/a.txt") {
		t.Errorf("Patch = %q, %v", patch, err)
	}

	// A diff over the cap is cut at a line boundary and marked.
	f.write("big.txt", strings.Repeat(strings.Repeat("x", 99)+"\n", MaxPatchBytes/100+100))
	big := f.commit("big")
	patch, err = f.open().Patch(ctx, base, big)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(patch), "\n"), "\n")
	if last := lines[len(lines)-1]; !strings.Contains(last, "diff truncated") || len(patch) > MaxPatchBytes+100 {
		t.Errorf("truncated patch: len %d, last line %q", len(patch), last)
	}
	if !Truncated(patch) {
		t.Error("Truncated is false for a truncated patch")
	}
	if small, err := f.open().Patch(ctx, base, "feature"); err != nil || Truncated(small) || Truncated(nil) {
		t.Errorf("Truncated is true for a complete or an empty patch (%v)", err)
	}
	if prev := lines[len(lines)-2]; len(prev) != 100 {
		t.Errorf("not cut at a line boundary: %q", prev)
	}
}

func TestNewRunChanged(t *testing.T) {
	f, ctx := newFixture(t), context.Background()
	r := f.open()
	head, _ := r.Resolve(ctx, "main")
	w := f.run(r, "main")

	if fi, err := os.Stat(w.Root); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("Root mode = %v, %v", fi.Mode(), err)
	}
	if w.Worktree != filepath.Join(w.Root, "repo") || w.Work != filepath.Join(w.Root, "work") {
		t.Errorf("layout: %+v", w)
	}
	if got, _ := w.git().text(ctx, "rev-parse", "HEAD"); got != head {
		t.Errorf("worktree HEAD = %q, want %q", got, head)
	}
	if branch, _ := w.git().text(ctx, "rev-parse", "--abbrev-ref", "HEAD"); branch != "HEAD" {
		t.Errorf("worktree is not detached: %q", branch)
	}
	if entries, _ := os.ReadDir(w.Work); len(entries) != 0 {
		t.Errorf("context not empty: %v", entries)
	}
	if changed, err := w.Changed(ctx); err != nil || len(changed) != 0 {
		t.Errorf("fresh worktree Changed = %v, %v", changed, err)
	}

	put(t, w, "a.txt", "modified\n")
	put(t, w, "sub/new file.txt", "new\n")
	put(t, w, "debug.log", "ignored\n")
	os.Remove(filepath.Join(w.Worktree, "b.txt"))
	os.Rename(filepath.Join(w.Worktree, "old.txt"), filepath.Join(w.Worktree, "renamed.txt"))

	changed, err := w.Changed(ctx)
	want := []string{"a.txt", "b.txt", "old.txt", "renamed.txt", "sub/new file.txt"}
	if err != nil || !slices.Equal(changed, want) {
		t.Errorf("Changed = %q, %v; want %q", changed, err, want)
	}

	// A staged rename is reported as one record with two names.
	w.git().run(ctx, "add", "-A")
	if changed, err := w.Changed(ctx); err != nil || !slices.Equal(changed, want) {
		t.Errorf("Changed with staged rename = %q, %v; want %q", changed, err, want)
	}
}

// A .git file repointed by an agent at its own git dir must be ignored.
func TestWorktreeGitFileNotTrusted(t *testing.T) {
	f, ctx := newFixture(t), context.Background()
	w := f.run(f.open(), "main")
	evil := filepath.Join(w.Worktree, "evil")
	marker := filepath.Join(w.Root, "pwned")
	f.git(w.Root, "init", "-q", "--bare", evil)
	script := filepath.Join(w.Root, "fsmonitor.sh")
	os.WriteFile(script, []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o755)
	f.git(evil, "config", "core.pager", script)
	f.git(evil, "config", "filter.x.clean", script)
	os.WriteFile(filepath.Join(w.Worktree, ".git"), []byte("gitdir: "+evil+"\n"), 0o644)
	put(t, w, ".gitattributes", "* filter=x\n")
	put(t, w, "a.txt", "changed\n")

	changed, err := w.Changed(ctx)
	if err != nil || !slices.Contains(changed, "a.txt") {
		t.Fatalf("Changed = %v, %v", changed, err)
	}
	if _, err := w.Commit(ctx, []string{"a.txt", ".gitattributes"}, "msg", "bot", "bot@example.com"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("program from attacker-controlled config was executed")
	}
}

func TestWriteWork(t *testing.T) {
	f := newFixture(t)
	w := f.run(f.open(), "main")
	if err := w.WriteWork("ci/logs/job.txt", []byte("log")); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(filepath.Join(w.Work, "ci", "logs", "job.txt")); string(data) != "log" {
		t.Errorf("content = %q", data)
	}
	os.Symlink(w.Root, filepath.Join(w.Work, "out"))
	for _, name := range []string{"", "../x", "a/../../x", "a/../b", "/etc/x", filepath.Join(w.Work, "x"), "out/x"} {
		if err := w.WriteWork(name, []byte("x")); err == nil {
			t.Errorf("WriteWork(%q) succeeded", name)
		}
	}
	if _, err := os.Stat(filepath.Join(w.Root, "x")); err == nil {
		t.Error("write escaped the context directory")
	}

	// A work directory swapped for a symlink is never written through.
	elsewhere := t.TempDir()
	if err := os.RemoveAll(w.Work); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, w.Work); err != nil {
		t.Fatal(err)
	}
	if err := w.WriteWork("spend.json", []byte("x")); err == nil {
		t.Error("WriteWork through a symlinked work directory succeeded")
	}
	if _, err := os.Stat(filepath.Join(elsewhere, "spend.json")); err == nil {
		t.Error("write followed the symlinked work directory")
	}
}

func TestCommit(t *testing.T) {
	f, ctx := newFixture(t), context.Background()
	r := f.open()
	w := f.run(r, "main")
	parent, _ := r.Resolve(ctx, "main")

	put(t, w, "a.txt", "modified\n")
	put(t, w, "new.txt", "new\n")
	put(t, w, "unrelated.txt", "leave me\n")
	os.Remove(filepath.Join(w.Worktree, "b.txt"))

	msg := "fix: things\n\nFirehose-Steward: 1\n"
	sha, err := w.Commit(ctx, []string{"a.txt", "./new.txt", "b.txt"}, msg, "Bot", "bot@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := w.git().text(ctx, "rev-parse", "HEAD"); got != sha || sha == parent {
		t.Errorf("HEAD = %q, Commit returned %q", got, sha)
	}
	if got, _ := r.git().text(ctx, "show", "-s", "--format=%an <%ae>|%cn <%ce>|%P|%B", sha); got != "Bot <bot@example.com>|Bot <bot@example.com>|"+parent+"|"+strings.TrimSpace(msg) {
		t.Errorf("commit = %q", got)
	}
	files, _ := r.git().text(ctx, "diff", "--name-status", "--no-renames", parent, sha)
	if files != "M\ta.txt\nD\tb.txt\nA\tnew.txt" {
		t.Errorf("committed files = %q", files)
	}
	if changed, _ := w.Changed(ctx); !slices.Equal(changed, []string{"unrelated.txt"}) {
		t.Errorf("Changed after commit = %q", changed)
	}
	if n, _ := r.CountTrailer(ctx, parent, sha, "Firehose-Steward"); n != 1 {
		t.Errorf("CountTrailer = %d", n)
	}

	// Nothing to commit: no paths, or a path without changes.
	for _, paths := range [][]string{nil, {"a.txt"}} {
		if _, err := w.Commit(ctx, paths, "m", "Bot", "bot@example.com"); !errors.Is(err, ErrNothingToCommit) {
			t.Errorf("Commit(%v) err = %v, want ErrNothingToCommit", paths, err)
		}
	}
	// Pathspec magic is taken literally and an ignored file is refused.
	put(t, w, "x.log", "ignored\n")
	for _, p := range []string{":(glob)**", "x.log", "nonexistent"} {
		if _, err := w.Commit(ctx, []string{p}, "m", "Bot", "bot@example.com"); err == nil {
			t.Errorf("Commit(%q) succeeded", p)
		}
	}
	if got, _ := w.git().text(ctx, "rev-parse", "HEAD"); got != sha {
		t.Error("a refused commit moved HEAD")
	}
}

func TestCommitRejects(t *testing.T) {
	f, ctx := newFixture(t), context.Background()
	w := f.run(f.open(), "main")
	head, _ := w.git().text(ctx, "rev-parse", "HEAD")
	outside := filepath.Join(w.Root, "outside")
	os.Mkdir(outside, 0o755)
	os.WriteFile(filepath.Join(outside, "f"), []byte("x"), 0o644)

	put(t, w, "sub/ok.txt", "x")
	os.Symlink("/etc/passwd", filepath.Join(w.Worktree, "abs-link"))
	os.Symlink("../../outside/f", filepath.Join(w.Worktree, "sub", "rel-link"))
	os.Symlink(outside, filepath.Join(w.Worktree, "dir-link"))
	os.Symlink("../a.txt", filepath.Join(w.Worktree, "sub", "inside-link"))
	put(t, w, "nested/file", "x")
	f.git(filepath.Join(w.Worktree, "nested"), "init", "-q")
	f.git(filepath.Join(w.Worktree, "nested"), "add", "file")
	f.git(filepath.Join(w.Worktree, "nested"), "commit", "-q", "-m", "nested")

	for _, p := range []string{
		"", ".", "..", "../outside/f", "sub/../../outside/f", filepath.Join(w.Worktree, "a.txt"),
		".git", ".git/config", ".GIT/config", "nested/.git/config", "sub/.git",
		"abs-link", "sub/rel-link", "dir-link", "dir-link/f", "nested",
	} {
		if sha, err := w.Commit(ctx, []string{"sub/ok.txt", p}, "m", "Bot", "bot@example.com"); err == nil {
			t.Errorf("Commit accepted %q (sha %s)", p, sha)
		}
	}
	if got, _ := w.git().text(ctx, "rev-parse", "HEAD"); got != head {
		t.Fatal("a refused commit moved HEAD")
	}
	if staged, _ := w.git().text(ctx, "diff", "--cached", "--name-only"); staged != "" {
		t.Errorf("a refused commit left paths staged: %q", staged)
	}
	if _, err := w.Commit(ctx, []string{"sub/ok.txt", "sub/inside-link"}, "m", "Bot", "bot@example.com"); err != nil {
		t.Errorf("symlink inside the worktree refused: %v", err)
	}
}

func TestPush(t *testing.T) {
	f, ctx := newFixture(t), context.Background()
	r := f.open()
	head, _ := r.Resolve(ctx, "main")
	w := f.run(r, head)
	put(t, w, "a.txt", "pushed\n")
	sha, err := w.Commit(ctx, []string{"a.txt"}, "push me", "Bot", "bot@example.com")
	if err != nil {
		t.Fatal(err)
	}
	for _, branch := range []string{"-x", "@{-1}", "a..b", "a b", ""} {
		if err := w.Push(ctx, f.remote, branch, head); err == nil || errors.Is(err, ErrRemoteMoved) {
			t.Errorf("Push(branch %q) err = %v", branch, err)
		}
	}
	if err := w.Push(ctx, f.remote, "main", "main"); err == nil {
		t.Error("Push accepted a non-SHA lease")
	}
	if err := w.Push(ctx, f.remote, "main", head); err != nil {
		t.Fatal(err)
	}
	f.git(f.seed, "fetch", "-q", "origin")
	if got := f.git(f.seed, "rev-parse", "origin/main"); got != sha {
		t.Errorf("remote main = %q, want %q", got, sha)
	}
}

func TestPushRemoteMoved(t *testing.T) {
	f, ctx := newFixture(t), context.Background()
	r := f.open()
	head, _ := r.Resolve(ctx, "main")
	w := f.run(r, head)
	put(t, w, "a.txt", "ours\n")
	if _, err := w.Commit(ctx, []string{"a.txt"}, "ours", "Bot", "bot@example.com"); err != nil {
		t.Fatal(err)
	}
	f.write("b.txt", "theirs\n")
	theirs := f.commit("remote advanced")

	if err := w.Push(ctx, f.remote, "main", head); !errors.Is(err, ErrRemoteMoved) {
		t.Fatalf("err = %v, want ErrRemoteMoved", err)
	}
	f.git(f.seed, "fetch", "-q", "origin")
	if got := f.git(f.seed, "rev-parse", "origin/main"); got != theirs {
		t.Errorf("remote main = %q, want it untouched at %q", got, theirs)
	}
	// A lease that matches the remote but is not an ancestor of HEAD would
	// overwrite history; it is refused before pushing.
	if err := w.Push(ctx, f.remote, "main", theirs); err == nil || errors.Is(err, ErrRemoteMoved) {
		t.Errorf("non-fast-forward push: err = %v", err)
	}
}

func TestClose(t *testing.T) {
	f, ctx := newFixture(t), context.Background()
	r := f.open()
	registered := func() string {
		out, _ := r.git().text(ctx, "worktree", "list", "--porcelain")
		return out
	}
	w, err := r.NewRun(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(registered(), w.Worktree) {
		t.Fatal("worktree not registered")
	}
	if err := w.Close(true); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(registered(), w.Worktree) {
		t.Error("worktree still registered after Close(true)")
	}
	if _, err := os.Stat(filepath.Join(w.Worktree, "a.txt")); err != nil {
		t.Errorf("Close(true) deleted the files: %v", err)
	}
	for range 2 {
		if err := w.Close(false); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(w.Root); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Root still exists: %v", err)
	}
	// The mirror stays usable for further runs.
	f.run(r, "main")
}

func TestGitEnvAuth(t *testing.T) {
	t.Setenv("FIREHOSE_TOKEN", "tok")
	t.Setenv("GIT_DIR", "/nonexistent")
	t.Setenv("GIT_SSH_COMMAND", "false")
	const header = "Authorization: Bearer s3cr3t-token-value"
	remote := forge.GitRemote{URL: "https://gitlab.example.com/group/proj.git", AuthHeader: header}
	dir := t.TempDir()
	cmd := gitCmd{dir: dir, remote: remote}.command(context.Background(), "fetch", "origin")
	if strings.Contains(strings.Join(cmd.Args, " "), "s3cr3t") {
		t.Errorf("auth header in argv: %q", cmd.Args)
	}
	env := map[string]string{}
	for _, kv := range cmd.Env {
		k, v, _ := strings.Cut(kv, "=")
		env[k] = v
	}
	for k, want := range map[string]string{
		"GIT_CONFIG_GLOBAL": "/dev/null", "GIT_CONFIG_NOSYSTEM": "1", "GIT_TERMINAL_PROMPT": "0", "GIT_OPTIONAL_LOCKS": "0",
	} {
		if env[k] != want {
			t.Errorf("%s = %q, want %q", k, env[k], want)
		}
	}
	for _, k := range []string{"FIREHOSE_TOKEN", "GIT_DIR", "GIT_SSH_COMMAND"} {
		if _, ok := env[k]; ok {
			t.Errorf("%s leaked into git's environment", k)
		}
	}
	if env["GIT_CONFIG_VALUE_"+headerIndex(env)] != header {
		t.Errorf("auth header not in GIT_CONFIG_VALUE_n: %q", cmd.Env)
	}

	// Git itself sees the header for the remote, and only for the remote.
	g := gitCmd{dir: dir, remote: remote}
	if got, err := g.text(context.Background(), "config", "--get-urlmatch", "http.extraHeader", remote.URL); err != nil || got != header {
		t.Errorf("git sees extraHeader %q, %v", got, err)
	}
	if got, _ := g.text(context.Background(), "config", "--get-urlmatch", "http.extraHeader", "https://evil.example.com/x.git"); got != "" {
		t.Errorf("header offered to another host: %q", got)
	}
	if got, _ := g.text(context.Background(), "config", "--get", "core.hooksPath"); got != "/dev/null" {
		t.Errorf("core.hooksPath = %q", got)
	}
	// Without a header, or for a non-HTTP remote, nothing is added.
	for _, r := range []forge.GitRemote{{URL: remote.URL}, {URL: "/srv/git/x.git", AuthHeader: header}} {
		if s := strings.Join(gitEnv(r), "\n"); strings.Contains(s, "extraHeader") {
			t.Errorf("unexpected header config for %+v", r.URL)
		}
	}
}

// headerIndex returns the n of the GIT_CONFIG_KEY_n entry for the auth header.
func headerIndex(env map[string]string) string {
	for k, v := range env {
		if strings.HasPrefix(k, "GIT_CONFIG_KEY_") && strings.HasSuffix(v, ".extraHeader") {
			return strings.TrimPrefix(k, "GIT_CONFIG_KEY_")
		}
	}
	return "missing"
}

func TestErrorsAreScrubbed(t *testing.T) {
	remote := forge.GitRemote{URL: "https://example.com/x.git", AuthHeader: "Authorization: Bearer s3cr3t-token-value"}
	got := scrub("fatal: bad header 'Authorization: Bearer s3cr3t-token-value', token s3cr3t-token-value, Bearer s3cr3t-token-value", remote)
	if strings.Contains(got, "s3cr3t") || !strings.Contains(got, "[redacted]") {
		t.Errorf("scrub = %q", got)
	}
	// End to end: git echoes an unknown argument back in its error.
	g := gitCmd{dir: t.TempDir(), remote: remote}
	_, err := g.run(context.Background(), "rev-parse", "--verify", "s3cr3t-token-value")
	if err == nil || strings.Contains(err.Error(), "s3cr3t") {
		t.Errorf("err = %v", err)
	}
}

func TestGitBoundedByContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := (gitCmd{dir: t.TempDir()}).run(ctx, "version"); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}

func TestCheckPaths(t *testing.T) {
	changed := []string{"src/a.go", "src/deep/b.go", "docs/readme.md", "ci/deploy.yml", ".gitlab-ci.yml", "vendor/x/y.go", "Makefile"}
	tests := []struct {
		name        string
		changed     []string
		allow, deny []string
		want        []string
	}{
		{"no rules", changed, nil, nil, nil},
		{"deny file", changed, nil, []string{".gitlab-ci.yml"}, []string{".gitlab-ci.yml"}},
		{"deny dir", changed, nil, []string{"ci/", "vendor/"}, []string{"ci/deploy.yml", "vendor/x/y.go"}},
		{"deny doublestar", changed, nil, []string{"**/*.yml"}, []string{".gitlab-ci.yml", "ci/deploy.yml"}},
		{"single star stays in one dir", changed, nil, []string{"src/*.go"}, []string{"src/a.go"}},
		{"allow dir", changed, []string{"src/"}, nil, []string{".gitlab-ci.yml", "Makefile", "ci/deploy.yml", "docs/readme.md", "vendor/x/y.go"}},
		{"allow glob", changed[:3], []string{"**/*.go", "docs/**"}, nil, nil},
		{"deny wins over allow", changed[:2], []string{"src/"}, []string{"src/deep/"}, []string{"src/deep/b.go"}},
		{"dir pattern covers the dir itself", []string{"sub", "subway"}, nil, []string{"sub/"}, []string{"sub"}},
		{"glob dir pattern", []string{"a/testdata/x", "testdata/y", "a/b"}, nil, []string{"**/testdata/"}, []string{"a/testdata/x", "testdata/y"}},
		{"always violations", []string{"/etc/passwd", "../x", "a/../b", ".git/config", ".git", "", "ok"}, []string{"**"}, nil,
			[]string{"", "../x", ".git", ".git/config", "/etc/passwd", "a/../b"}},
		{".github is not .git", []string{".github/workflows/x.yml", ".gitignore"}, nil, nil, nil},
		{"bad deny glob fails closed", []string{"a"}, nil, []string{"[a"}, []string{"a"}},
		{"bad allow glob fails closed", []string{"a"}, []string{"[a"}, nil, []string{"a"}},
		{"sorted and unique", []string{"b", "a", "b"}, []string{"none"}, nil, []string{"a", "b"}},
	}
	for _, tt := range tests {
		if got := CheckPaths(tt.changed, tt.allow, tt.deny); !slices.Equal(got, tt.want) {
			t.Errorf("%s: got %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestLockMR(t *testing.T) {
	m := &Manager{StateDir: t.TempDir()}
	unlock, err := m.LockMR("group/proj", 7)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(m.StateDir, "locks", "group!proj!7.lock")); err != nil {
		t.Error(err)
	}
	if _, err := m.LockMR("group/proj", 7); !errors.Is(err, ErrLocked) {
		t.Errorf("second lock: err = %v, want ErrLocked", err)
	}
	other, err := m.LockMR("group/proj", 8)
	if err != nil {
		t.Errorf("lock on another MR: %v", err)
	} else {
		other()
	}
	unlock()
	unlock()
	again, err := m.LockMR("group/proj", 7)
	if err != nil {
		t.Fatalf("lock after unlock: %v", err)
	}
	again()
}

func TestCommitsSince(t *testing.T) {
	f, ctx := newFixture(t), context.Background()
	first := f.git(f.seed, "rev-parse", "HEAD")
	f.write("a.txt", "two\n")
	second := f.commit("second")
	f.write("a.txt", "three\n")
	third := f.commit("third")
	// A commit that is in the mirror but not in the history of main.
	f.git(f.seed, "checkout", "-q", "-b", "side", first)
	f.write("b.txt", "side\n")
	f.git(f.seed, "add", "-A")
	f.git(f.seed, "commit", "-q", "-m", "side")
	f.git(f.seed, "push", "-q", "origin", "side")
	side := f.git(f.seed, "rev-parse", "HEAD")
	r := f.open()

	tests := []struct {
		name, anc, head string
		n               int
		ok              bool
	}{
		{"two behind", first, third, 2, true},
		{"one behind", second, third, 1, true},
		{"same commit", third, third, 0, true},
		{"descendant is not an ancestor", third, first, 0, false},
		{"other branch", side, third, 0, false},
		{"unknown commit", strings.Repeat("ab", 20), third, 0, false},
		{"not a revision", "--all", third, 0, false},
	}
	for _, tt := range tests {
		if n, ok := r.CommitsSince(ctx, tt.anc, tt.head); n != tt.n || ok != tt.ok {
			t.Errorf("%s: CommitsSince = %d, %v; want %d, %v", tt.name, n, ok, tt.n, tt.ok)
		}
	}
}

func TestListDir(t *testing.T) {
	f, ctx := newFixture(t), context.Background()
	if err := os.MkdirAll(filepath.Join(f.seed, "fx/sub.yml"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.write("fx/b.yml", "b\n")
	f.write("fx/a.yml", "a\n")
	f.write("fx/notes.txt", "n\n")
	f.write("fx/sub.yml/inner.yml", "i\n")
	if err := os.Symlink("a.yml", filepath.Join(f.seed, "fx/link.yml")); err != nil {
		t.Fatal(err)
	}
	sha := f.commit("fixtures")
	r := f.open()
	got, err := r.ListDir(ctx, sha, "fx/")
	if want := []string{"fx/a.yml", "fx/b.yml", "fx/notes.txt"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("ListDir = %q, %v; want %q", got, err, want)
	}
	if got, err := r.ListDir(ctx, sha, "missing"); err != nil || len(got) != 0 {
		t.Errorf("missing dir: %q, %v", got, err)
	}
}
