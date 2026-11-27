package diff

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// git runs git in dir with an isolated identity and config.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir,
		"-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, dir, name, content string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// repo builds a repository with a base and a head commit and returns both.
func repo(t *testing.T) (dir, base, head string) {
	t.Helper()
	dir = t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	write(t, dir, "keep.txt", "one\ntwo\nthree\n")
	write(t, dir, "gone.txt", "bye\nbye\n")
	write(t, dir, "old name.txt", "a\nb\nc\nd\ne\nf\ng\nh\n")
	write(t, dir, "img.bin", "\x00\x01\x02")
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-qm", "base")
	base = git(t, dir, "rev-parse", "HEAD")

	write(t, dir, "keep.txt", "one\n2\nthree\nfour\n")
	git(t, dir, "rm", "-q", "gone.txt")
	git(t, dir, "rm", "-q", "old name.txt")
	write(t, dir, "dir/new näme.txt", "a\nb\nc\nd\ne\nf\ng\nh\ni\n")
	write(t, dir, "img.bin", "\x00\x03\x04\x05")
	write(t, dir, "tab\there.txt", "x\n")
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-qm", "head")
	head = git(t, dir, "rev-parse", "HEAD")
	return
}

var wantHead = []File{
	{Path: "dir/new näme.txt", OldPath: "old name.txt", Status: "R", Added: 1},
	{Path: "gone.txt", Status: "D", Deleted: 2},
	{Path: "img.bin", Status: "M", Binary: true},
	{Path: "keep.txt", Status: "M", Added: 2, Deleted: 1},
	{Path: "tab\there.txt", Status: "A", Added: 1},
}

func TestFromGit(t *testing.T) {
	dir, base, head := repo(t)
	bare := filepath.Join(t.TempDir(), "bare.git")
	git(t, dir, "clone", "-q", "--bare", dir, bare)

	for name, gitDir := range map[string]string{"worktree": dir, "bare": bare} {
		t.Run(name, func(t *testing.T) {
			d, err := FromGit(context.Background(), gitDir, base, head)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(d.Files, wantHead) {
				t.Errorf("got  %+v\nwant %+v", d.Files, wantHead)
			}
		})
	}

	t.Run("empty", func(t *testing.T) {
		d, err := FromGit(context.Background(), dir, head, head)
		if err != nil || len(d.Files) != 0 {
			t.Errorf("got %+v, %v", d, err)
		}
	})
	t.Run("two-dot", func(t *testing.T) {
		// Reversed, the rename goes the other way and the deletion is an add.
		d, err := FromGit(context.Background(), dir, head, base)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, f := range d.Files {
			got[f.Path] = f.Status
		}
		if got["gone.txt"] != "A" || got["old name.txt"] != "R" || got["tab\there.txt"] != "D" {
			t.Errorf("got %v", got)
		}
	})
	t.Run("errors", func(t *testing.T) {
		for _, rev := range []string{"nosuchrev", "--output=/dev/null"} {
			if _, err := FromGit(context.Background(), dir, rev, head); err == nil {
				t.Errorf("base %q: want error", rev)
			}
		}
		if _, err := FromGit(context.Background(), t.TempDir(), base, head); err == nil {
			t.Error("not a repository: want error")
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := FromGit(ctx, dir, base, head); err != context.Canceled {
			t.Errorf("cancelled: got %v", err)
		}
	})
}

func TestFromWorkingTree(t *testing.T) {
	dir, base, head := repo(t)

	d, err := FromWorkingTree(context.Background(), dir, base)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(d.Files, wantHead) {
		t.Errorf("clean tree: got %+v\nwant %+v", d.Files, wantHead)
	}

	write(t, dir, "staged.txt", "s\n")
	git(t, dir, "add", "staged.txt")
	write(t, dir, "keep.txt", "one\n2\nthree\nfour\nfive\n") // unstaged
	write(t, dir, "untracked.txt", "u\n")

	d, err = FromWorkingTree(context.Background(), dir, head)
	if err != nil {
		t.Fatal(err)
	}
	want := []File{
		{Path: "keep.txt", Status: "M", Added: 1},
		{Path: "staged.txt", Status: "A", Added: 1},
	}
	if !reflect.DeepEqual(d.Files, want) {
		t.Errorf("dirty tree: got %+v\nwant %+v", d.Files, want)
	}
}

func TestParseMalformed(t *testing.T) {
	for _, in := range []string{
		":100644 100644 a b M\x00",                 // missing path
		":100644 100644 a b R100\x00old\x00",       // missing new path
		"1\t2\tunknown.txt\x00",                    // counts without a raw record
		":100644 100644 a b M\x00f\x00x\ty\tf\x00", // bad counts
		"garbage\x00",
	} {
		if _, err := parse(in); err == nil {
			t.Errorf("parse(%q): want error", in)
		}
	}
}
