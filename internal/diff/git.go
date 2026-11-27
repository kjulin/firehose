package diff

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

// FromGit computes the diff from base to head in the repository at gitDir,
// which may be a bare repository or a worktree. The comparison is two-dot:
// pass the merge base as base to get what a merge request changes.
func FromGit(ctx context.Context, gitDir, base, head string) (Diff, error) {
	return run(ctx, gitDir, base, head)
}

// FromWorkingTree computes the diff from base to the working tree of repoDir,
// including staged changes (`git diff base`). Untracked files are not included.
func FromWorkingTree(ctx context.Context, repoDir, base string) (Diff, error) {
	return run(ctx, repoDir, base)
}

func run(ctx context.Context, dir string, revs ...string) (Diff, error) {
	args := []string{"-C", dir, "diff", "--raw", "--numstat", "-z", "-M",
		"--no-ext-diff", "--no-textconv", "--end-of-options"}
	args = append(append(args, revs...), "--")
	cmd := exec.CommandContext(ctx, "git", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return Diff{}, ctx.Err()
		}
		return Diff{}, fmt.Errorf("git diff %s: %w: %s", strings.Join(revs, " "), err, strings.TrimSpace(stderr.String()))
	}
	d, err := parse(string(out))
	if err != nil {
		return Diff{}, fmt.Errorf("git diff %s: %w", strings.Join(revs, " "), err)
	}
	return d, nil
}

// parse reads `git diff --raw --numstat -z` output: NUL-separated raw records
// (":modes shas STATUS", path[, new path]) carrying the status, followed by
// numstat records ("added\tdeleted\tpath", or "added\tdeleted\t", old, new
// for a rename) carrying the line counts.
func parse(out string) (Diff, error) {
	toks := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	if out == "" {
		toks = nil
	}
	next := func() (string, error) {
		if len(toks) == 0 {
			return "", fmt.Errorf("unexpected end of output")
		}
		t := toks[0]
		toks = toks[1:]
		return t, nil
	}

	var d Diff
	byPath := map[string]int{} // new path -> index in d.Files
	for len(toks) > 0 {
		rec, _ := next()
		if strings.HasPrefix(rec, ":") {
			status := rec[strings.LastIndexByte(rec, ' ')+1:]
			f := File{Status: "M"} // also type changes (T) and unmerged (U)
			var err error
			if f.Path, err = next(); err != nil {
				return Diff{}, err
			}
			switch {
			case status == "A", status == "D":
				f.Status = status
			case strings.HasPrefix(status, "R"), strings.HasPrefix(status, "C"):
				f.OldPath = f.Path
				if f.Path, err = next(); err != nil {
					return Diff{}, err
				}
				if status[0] == 'R' {
					f.Status = "R"
				} else {
					f.Status, f.OldPath = "A", "" // a copy adds a file
				}
			}
			byPath[f.Path] = len(d.Files)
			d.Files = append(d.Files, f)
			continue
		}

		parts := strings.SplitN(rec, "\t", 3)
		if len(parts) != 3 {
			return Diff{}, fmt.Errorf("unexpected record %q", rec)
		}
		path := parts[2]
		if path == "" { // rename or copy: old and new path follow
			var err error
			if _, err = next(); err != nil {
				return Diff{}, err
			}
			if path, err = next(); err != nil {
				return Diff{}, err
			}
		}
		i, ok := byPath[path]
		if !ok {
			return Diff{}, fmt.Errorf("line counts for unknown path %q", path)
		}
		f := &d.Files[i]
		if parts[0] == "-" && parts[1] == "-" {
			f.Binary = true
			continue
		}
		var err error
		if f.Added, err = strconv.Atoi(parts[0]); err != nil {
			return Diff{}, fmt.Errorf("unexpected record %q", rec)
		}
		if f.Deleted, err = strconv.Atoi(parts[1]); err != nil {
			return Diff{}, fmt.Errorf("unexpected record %q", rec)
		}
	}
	return d, nil
}
