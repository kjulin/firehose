package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/kjulin/firehose/internal/forge"
)

var (
	// ErrRemoteMoved is returned by Push when the remote branch is no longer
	// at the expected SHA.
	ErrRemoteMoved = errors.New("workspace: remote branch moved")
	// ErrNothingToCommit is returned by Commit when the given paths hold no
	// change relative to HEAD.
	ErrNothingToCommit = errors.New("workspace: nothing to commit")
)

// Run is the private directory of one run: the worktree agents work in and
// the scratch directory with the exported merge request context.
type Run struct {
	Root     string // private directory, mode 0700
	Worktree string // Root/repo, detached checkout
	Context  string // Root/context

	repo   *Repo
	gitDir string // per-worktree git dir inside the mirror
}

// git returns a command bound to the worktree. GIT_DIR and GIT_WORK_TREE are
// set explicitly, so the .git file in the worktree, which an agent could
// repoint at a git dir of its own with hostile config, is never consulted.
func (w *Run) git() gitCmd {
	return gitCmd{dir: w.Worktree, env: []string{"GIT_DIR=" + w.gitDir, "GIT_WORK_TREE=" + w.Worktree}}
}

// WriteContext writes data to the file name inside Context, creating parent
// directories. name may contain subdirectories but must be relative and free
// of ".." elements; symlinks leading out of Context are not followed.
func (w *Run) WriteContext(name string, data []byte) error {
	if !filepath.IsLocal(name) || slices.Contains(strings.Split(filepath.ToSlash(name), "/"), "..") {
		return fmt.Errorf("workspace: context name %q escapes the context directory", name)
	}
	root, err := os.OpenRoot(w.Context)
	if err != nil {
		return err
	}
	defer root.Close()
	if dir := filepath.Dir(name); dir != "." {
		if err := root.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	return root.WriteFile(name, data, 0o600)
}

// Reset restores the worktree to exactly HEAD: tracked files are reverted and
// everything untracked, ignored files included, is removed. It is used to
// discard what one agent left behind before another agent reads the checkout.
func (w *Run) Reset(ctx context.Context) error {
	if _, err := w.git().run(ctx, "reset", "--hard", "--quiet", "HEAD"); err != nil {
		return err
	}
	_, err := w.git().run(ctx, "clean", "-ffdxq")
	return err
}

// ResetContext empties the context directory. If an agent replaced it with
// something else (a symlink, a file), that is removed and a fresh directory
// is created.
func (w *Run) ResetContext() error {
	if err := os.RemoveAll(w.Context); err != nil {
		return err
	}
	return os.Mkdir(w.Context, 0o700)
}

// Changed lists the paths changed in the worktree relative to HEAD: modified,
// added (untracked, respecting .gitignore), deleted and renamed (both names).
// The result is sorted, unique and slash-separated. Submodule contents are
// not inspected; an untracked nested repository is listed as one path.
func (w *Run) Changed(ctx context.Context) ([]string, error) {
	out, err := w.git().run(ctx, "status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignore-submodules=all")
	if err != nil {
		return nil, err
	}
	var paths []string
	recs := strings.Split(string(out), "\x00")
	for i := 0; i < len(recs); i++ {
		rec := recs[i]
		if len(rec) < 4 {
			continue
		}
		paths = append(paths, strings.TrimSuffix(rec[3:], "/"))
		// A rename or copy is followed by a second record: the old name.
		if strings.ContainsAny(rec[:2], "RC") && i+1 < len(recs) {
			i++
			paths = append(paths, recs[i])
		}
	}
	slices.Sort(paths)
	return slices.Compact(paths), nil
}

// checkPath validates one path given to Commit and returns it cleaned.
func (w *Run) checkPath(p string) (string, error) {
	c := filepath.ToSlash(filepath.Clean(p))
	if p == "" || c == "." || !filepath.IsLocal(c) {
		return "", fmt.Errorf("workspace: path %q escapes the worktree", p)
	}
	for part := range strings.SplitSeq(c, "/") {
		if strings.EqualFold(part, ".git") {
			return "", fmt.Errorf("workspace: path %q is inside a git directory", p)
		}
	}
	// A parent that is a symlink needs no check here: git itself refuses to
	// add a path "beyond a symbolic link".
	if target, err := os.Readlink(filepath.Join(w.Worktree, c)); err == nil {
		if filepath.IsAbs(target) || !filepath.IsLocal(filepath.Join(filepath.Dir(c), target)) {
			return "", fmt.Errorf("workspace: path %q is a symlink pointing outside the worktree", p)
		}
	}
	return c, nil
}

// Commit stages exactly the given paths (git add -A) and commits them with
// the message and identity, returning the new SHA. It refuses any path that,
// after cleaning, escapes the worktree, is under a .git directory or is a
// symlink pointing outside the worktree, and any nested repository (gitlink).
// Hooks do not run. It returns ErrNothingToCommit if the paths hold no change.
//
// Staging runs clean filters only for drivers defined in git config. The
// attacker controls .gitattributes and so can name a filter, but cannot
// define one: config comes from the mirror and the command line, never from
// the tree. An undefined filter is a no-op.
func (w *Run) Commit(ctx context.Context, paths []string, message, authorName, authorEmail string) (sha string, err error) {
	var spec bytes.Buffer
	for _, p := range paths {
		c, err := w.checkPath(p)
		if err != nil {
			return "", err
		}
		spec.WriteString(c)
		spec.WriteByte(0)
	}
	if spec.Len() == 0 {
		return "", ErrNothingToCommit
	}
	g := w.git()
	// Start from an index equal to HEAD so that nothing but paths is committed.
	if _, err := g.run(ctx, "reset", "--quiet"); err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			g.run(context.WithoutCancel(ctx), "reset", "--quiet")
		}
	}()
	add := g
	add.stdin = spec.Bytes() // pathspecs are literal: GIT_LITERAL_PATHSPECS
	if _, err := add.run(ctx, "add", "-A", "--pathspec-from-file=-", "--pathspec-file-nul"); err != nil {
		return "", err
	}
	staged, err := g.run(ctx, "diff", "--cached", "--raw", "-z", "--no-renames", "--no-ext-diff")
	if err != nil {
		return "", err
	}
	if len(staged) == 0 {
		return "", ErrNothingToCommit
	}
	recs := strings.Split(string(staged), "\x00")
	for i := 0; i+1 < len(recs); i += 2 {
		if f := strings.Fields(recs[i]); len(f) < 2 || f[0] == ":160000" || f[1] == "160000" {
			return "", fmt.Errorf("workspace: refusing to commit nested repository %q", recs[i+1])
		}
	}
	commit := g
	commit.stdin = []byte(message)
	commit.env = append(slices.Clone(g.env),
		"GIT_AUTHOR_NAME="+authorName, "GIT_AUTHOR_EMAIL="+authorEmail,
		"GIT_COMMITTER_NAME="+authorName, "GIT_COMMITTER_EMAIL="+authorEmail)
	if _, err := commit.run(ctx, "commit", "--quiet", "--no-verify", "--no-gpg-sign", "--file=-"); err != nil {
		return "", err
	}
	return g.text(ctx, "rev-parse", "HEAD")
}

var shaRE = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// Push pushes HEAD to refs/heads/<branch> on the remote, only if the remote
// branch is still at expectSHA: the push carries
// --force-with-lease=refs/heads/<branch>:<expectSHA> as a compare-and-swap,
// and HEAD must descend from expectSHA, so it is always a fast-forward. It
// returns an error wrapping ErrRemoteMoved when the lease fails.
func (w *Run) Push(ctx context.Context, remote forge.GitRemote, branch, expectSHA string) error {
	if err := checkRemote(remote); err != nil {
		return err
	}
	if !shaRE.MatchString(expectSHA) {
		return fmt.Errorf("workspace: expected SHA %q is not a full SHA", expectSHA)
	}
	g := w.git()
	// --branch also expands "@{-1}" and friends; only accept a literal name.
	if strings.HasPrefix(branch, "-") {
		return fmt.Errorf("workspace: invalid branch name %q", branch)
	}
	if name, err := g.text(ctx, "check-ref-format", "--branch", branch); err != nil || name != branch {
		return fmt.Errorf("workspace: invalid branch name %q", branch)
	}
	if _, err := g.run(ctx, "merge-base", "--is-ancestor", expectSHA, "HEAD"); err != nil {
		return fmt.Errorf("workspace: HEAD does not descend from %s: %w", expectSHA, err)
	}
	ref := "refs/heads/" + branch
	g.remote = remote
	out, err := g.run(ctx, "push", "--porcelain", "--no-verify", "--no-recurse-submodules",
		"--force-with-lease="+ref+":"+expectSHA, remote.URL, "HEAD:"+ref)
	if err == nil {
		return nil
	}
	if status := scrub(strings.TrimSpace(string(out)), remote); strings.Contains(status, "(stale info)") {
		err = fmt.Errorf("%w: %s is no longer at %s", ErrRemoteMoved, ref, expectSHA)
	} else if status != "" {
		err = fmt.Errorf("%w: %s", err, status)
	}
	return err
}

// Close removes the worktree registration from the mirror and, unless keep,
// deletes Root. With keep the files stay for inspection but are no longer a
// usable git worktree. It is safe to call more than once.
func (w *Run) Close(keep bool) error {
	var err error
	if w.gitDir != "" {
		err = os.RemoveAll(w.gitDir)
	}
	if !keep {
		err = errors.Join(err, os.RemoveAll(w.Root))
	}
	return err
}
