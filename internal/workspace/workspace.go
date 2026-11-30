// Package workspace owns the git side of a run: a bare mirror per project, a
// throwaway worktree per run, and the only code path that commits and pushes.
//
// The content of a worktree is a merge request head and therefore attacker
// controlled, and an agent may have written anything into it. Every git
// invocation ignores system and global config, disables hooks, fsmonitor,
// credential helpers and external diff with command-line precedence, and
// worktree commands name GIT_DIR explicitly instead of trusting the worktree's
// .git file. The remaining config is that of the mirror, which only this
// package writes.
package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/kjulin/firehose/internal/forge"
)

// MaxPatchBytes caps the output of Repo.Patch.
const MaxPatchBytes = 2 << 20

// Manager lays out all workspace state under StateDir: mirrors in
// mirrors/<project>.git, runs in runs/<project>-<random>, locks in locks/.
type Manager struct{ StateDir string }

// Repo is the bare mirror of one project.
type Repo struct {
	GitDir string

	runs string // directory that holds run roots
	name string // sanitised project
}

// sanitise turns a project path into a single file name: "/" becomes "!" and
// any other byte outside [A-Za-z0-9._-] is percent-encoded.
func sanitise(project string) (string, error) {
	if project == "" {
		return "", errors.New("workspace: empty project")
	}
	var b strings.Builder
	for i := 0; i < len(project); i++ {
		switch c := project[i]; {
		case c == '/':
			b.WriteByte('!')
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '_', c == '-':
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String(), nil
}

// LogDir creates and returns a private directory for the logs of one run:
// StateDir/logs/<project>_<iid>/<timestamp>. Unlike a run directory it is
// never removed.
func (m *Manager) LogDir(project string, iid int, t time.Time) (string, error) {
	name, err := sanitise(project)
	if err != nil {
		return "", err
	}
	state, err := filepath.Abs(m.StateDir)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(state, "logs", fmt.Sprintf("%s_%d", strings.ReplaceAll(name, "!", "_"), iid), t.Format("20060102-150405"))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

// Open ensures a bare mirror of the project exists and fetches all branches
// into it (refs/heads/*, pruned). The auth header is passed to git through
// the environment only; the URL stored in the mirror carries no credentials.
func (m *Manager) Open(ctx context.Context, project string, remote forge.GitRemote) (*Repo, error) {
	name, err := sanitise(project)
	if err != nil {
		return nil, err
	}
	if err := checkRemote(remote); err != nil {
		return nil, err
	}
	state, err := filepath.Abs(m.StateDir)
	if err != nil {
		return nil, err
	}
	// The mirror's path goes into a sandbox rule, so that the reviewer's git
	// can read the history; "!" is a pattern character there. "@" cannot be
	// part of a project path, so the name stays unambiguous.
	mirrors := filepath.Join(state, "mirrors")
	r := &Repo{GitDir: filepath.Join(mirrors, strings.ReplaceAll(name, "!", "@")+".git"), runs: filepath.Join(state, "runs"), name: name}
	for _, d := range []string{mirrors, r.runs} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	// A mirror made by an earlier version is kept, under its new name.
	if old := filepath.Join(mirrors, name+".git"); old != r.GitDir {
		if _, err := os.Stat(r.GitDir); errors.Is(err, fs.ErrNotExist) {
			if err := os.Rename(old, r.GitDir); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return nil, err
			}
		}
	}
	// Serialise fetches of one mirror; concurrent ones would fight over ref locks.
	unlock, err := m.flockWait(ctx, name+".mirror")
	if err != nil {
		return nil, err
	}
	defer unlock()

	if _, err := os.Stat(filepath.Join(r.GitDir, "HEAD")); err != nil {
		if _, err := (gitCmd{dir: state}).run(ctx, "init", "--quiet", "--bare", "--template=", r.GitDir); err != nil {
			return nil, err
		}
	}
	g := r.git()
	if _, err := g.run(ctx, "config", "remote.origin.url", remote.URL); err != nil {
		return nil, err
	}
	g.remote = remote
	if _, err := g.run(ctx, "fetch", "--quiet", "--prune", "--no-tags", "--no-recurse-submodules",
		"origin", "+refs/heads/*:refs/heads/*"); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *Repo) git() gitCmd {
	return gitCmd{dir: r.GitDir, env: []string{"GIT_DIR=" + r.GitDir}}
}

// Resolve returns the full SHA of the commit rev names. rev may be a branch
// name, a full ref such as refs/heads/x, or a SHA.
func (r *Repo) Resolve(ctx context.Context, rev string) (sha string, err error) {
	if err := checkRev(rev); err != nil {
		return "", err
	}
	return r.git().text(ctx, "rev-parse", "--verify", "--quiet", rev+"^{commit}")
}

// Has reports whether the commit sha is present in the mirror.
func (r *Repo) Has(ctx context.Context, sha string) bool {
	if checkRev(sha) != nil {
		return false
	}
	_, err := r.git().run(ctx, "cat-file", "-e", sha+"^{commit}")
	return err == nil
}

// MergeBase returns the best common ancestor of a and b.
func (r *Repo) MergeBase(ctx context.Context, a, b string) (string, error) {
	if err := checkRev(a, b); err != nil {
		return "", err
	}
	return r.git().text(ctx, "merge-base", a, b)
}

// ReadFile returns the file at rev:path. The error satisfies
// errors.Is(err, fs.ErrNotExist) when the path does not exist at that rev.
func (r *Repo) ReadFile(ctx context.Context, rev, path string) ([]byte, error) {
	sha, err := r.Resolve(ctx, rev)
	if err != nil {
		return nil, err
	}
	obj := sha + ":" + path
	out, err := r.git().run(ctx, "cat-file", "blob", obj)
	if err != nil && ctx.Err() == nil {
		if _, missing := r.git().run(ctx, "cat-file", "-e", obj); missing != nil {
			return nil, &fs.PathError{Op: "read", Path: path, Err: fs.ErrNotExist}
		}
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ListDir returns the paths of the regular files directly in dir at rev,
// relative to the repository root and sorted. Subdirectories, submodules and
// symlinks are left out. A missing dir gives an empty list.
func (r *Repo) ListDir(ctx context.Context, rev, dir string) ([]string, error) {
	if err := checkRev(rev); err != nil {
		return nil, err
	}
	out, err := r.git().run(ctx, "ls-tree", "-z", rev, "--", strings.TrimSuffix(dir, "/")+"/")
	if err != nil {
		return nil, err
	}
	var paths []string
	for rec := range strings.SplitSeq(string(out), "\x00") {
		// <mode> SP <type> SP <object> TAB <path>
		meta, p, ok := strings.Cut(rec, "\t")
		if mode, _, _ := strings.Cut(meta, " "); ok && (mode == "100644" || mode == "100755") {
			paths = append(paths, p)
		}
	}
	return paths, nil
}

// Patch returns `git diff base head` as unified diff text. Output beyond
// MaxPatchBytes is cut at a line boundary and replaced by a marker line.
func (r *Repo) Patch(ctx context.Context, base, head string) ([]byte, error) {
	if err := checkRev(base, head); err != nil {
		return nil, err
	}
	g := r.git()
	g.limit = MaxPatchBytes + 1
	out, err := g.run(ctx, "diff", "--no-ext-diff", "--no-textconv", "--no-color", base, head, "--")
	if err != nil {
		return nil, err
	}
	if len(out) > MaxPatchBytes {
		out = out[:MaxPatchBytes]
		out = out[:bytes.LastIndexByte(out, '\n')+1]
		out = append(out, truncationMarker()...)
	}
	return out, nil
}

func truncationMarker() []byte {
	return fmt.Appendf(nil, "[firehose: diff truncated at %d bytes]\n", MaxPatchBytes)
}

// Truncated reports whether patch, as returned by Patch, was cut at
// MaxPatchBytes. A complete diff cannot end in the marker line: a line of
// diff content starts with a space, "+", "-" or "\".
func Truncated(patch []byte) bool {
	m := truncationMarker()
	return bytes.Equal(patch, m) || bytes.HasSuffix(patch, append([]byte("\n"), m...))
}

var trailerKey = regexp.MustCompile(`^[A-Za-z0-9-]+$`)

// TrailerCommits returns the commits in base..head whose message carries a
// trailer with the given key, newest first.
func (r *Repo) TrailerCommits(ctx context.Context, base, head, key string) ([]string, error) {
	if err := checkRev(base, head); err != nil {
		return nil, err
	}
	key = strings.TrimSuffix(key, ":")
	if !trailerKey.MatchString(key) {
		return nil, fmt.Errorf("workspace: invalid trailer key %q", key)
	}
	out, err := r.git().run(ctx, "log", "--format=%x00%H%x01%(trailers:key="+key+",only)", base+".."+head, "--")
	if err != nil {
		return nil, err
	}
	var shas []string
	for rec := range bytes.SplitSeq(out, []byte{0}) {
		sha, trailers, _ := bytes.Cut(rec, []byte{1})
		if len(bytes.TrimSpace(trailers)) > 0 {
			shas = append(shas, string(bytes.TrimSpace(sha)))
		}
	}
	return shas, nil
}

// NewRun creates Root (a fresh private directory, mode 0700), a detached
// worktree of sha at Root/repo and an empty directory Root/work.
//
// The checkout writes attacker-controlled files but runs nothing: hooks are
// disabled, submodules are not recursed into, and smudge filters named in
// .gitattributes only exist if a driver is configured, which the mirror's
// config never does.
func (r *Repo) NewRun(ctx context.Context, sha string) (*Run, error) {
	sha, err := r.Resolve(ctx, sha)
	if err != nil {
		return nil, err
	}
	// The run directory goes into sandbox rules, where "!" and friends are
	// pattern characters, so its name is plainer than the mirror's.
	root, err := os.MkdirTemp(r.runs, strings.NewReplacer("!", "_", "%", "_").Replace(r.name)+"-")
	if err != nil {
		return nil, err
	}
	w := &Run{Root: root, Worktree: filepath.Join(root, "repo"), Work: filepath.Join(root, "work"), repo: r}
	if err = os.Mkdir(w.Work, 0o700); err == nil {
		err = os.Mkdir(filepath.Join(root, "logs"), 0o700)
	}
	if err == nil {
		_, err = r.git().run(ctx, "worktree", "add", "--quiet", "--detach", w.Worktree, sha)
	}
	if err == nil {
		w.gitDir, err = r.adminDir(w.Worktree)
	}
	if err != nil {
		w.Close(false)
		return nil, err
	}
	return w, nil
}

// adminDir reads the worktree's .git file, right after git wrote it, and
// returns the per-worktree git directory inside the mirror.
func (r *Repo) adminDir(worktree string) (string, error) {
	data, err := os.ReadFile(filepath.Join(worktree, ".git"))
	if err != nil {
		return "", err
	}
	dir, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir: ")
	mirror, err := filepath.EvalSymlinks(r.GitDir)
	if err != nil {
		return "", err
	}
	if parent := filepath.Dir(dir); !ok || (parent != filepath.Join(mirror, "worktrees") && parent != filepath.Join(r.GitDir, "worktrees")) {
		return "", fmt.Errorf("workspace: unexpected worktree git dir %q", dir)
	}
	return dir, nil
}
