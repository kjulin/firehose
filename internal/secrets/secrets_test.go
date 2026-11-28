package secrets

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const tok = "glpat-S3cr3t+Tok/en_42"

// fakeGlab puts a glab script on a PATH that otherwise only has sh's tools.
func fakeGlab(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if script != "" {
		if err := os.WriteFile(filepath.Join(dir, "glab"), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+":/usr/bin:/bin")
	// Keep git away from the real credential helpers of this machine.
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(dir, "gitconfig"))
}

// fakeGitCredential makes git's credential helper answer for one host.
func fakeGitCredential(t *testing.T, host, password string) {
	t.Helper()
	helper := `!f() { grep -qx "host=` + host + `" && echo username=x && echo "password=` + password + `"; }; f`
	cfg := "[credential]\n\thelper = \"" + strings.ReplaceAll(helper, `"`, `\"`) + "\"\n"
	if err := os.WriteFile(os.Getenv("GIT_CONFIG_GLOBAL"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLoadTokenGitCredential(t *testing.T) {
	if _, err := os.Stat("/usr/bin/git"); err != nil {
		t.Skip("no git")
	}
	fakeGlab(t, "exit 1") // installed, not logged in
	fakeGitCredential(t, "gitlab.example.com", tok)
	token, source, err := LoadToken("FH_UNSET", "", "gitlab.example.com", "glab")
	if err != nil || token != tok || source != "git-credential" {
		t.Fatalf("got %q, %q, %v", token, source, err)
	}
	if token, _, err := LoadToken("FH_UNSET", "", "other.example.com", "glab"); err == nil || token != "" {
		t.Fatalf("other host: got %q, %v; want the glab error", token, err)
	}
	fakeGlab(t, "echo from-glab") // a CLI login wins
	fakeGitCredential(t, "gitlab.example.com", tok)
	if token, source, _ := LoadToken("FH_UNSET", "", "gitlab.example.com", "glab"); token != "from-glab" || source != "glab" {
		t.Fatalf("got %q, %q; want the glab login", token, source)
	}
}

func TestLoadToken(t *testing.T) {
	fakeGlab(t, `[ "$*" = "config get token --host gitlab.example.com" ] && echo glab-token-value`)
	t.Setenv("FH_TOKEN", "  "+tok+"\n")
	t.Setenv("FH_EMPTY", "")

	tests := []struct {
		name, env, command, host string
		token, source            string
	}{
		{"env wins", "FH_TOKEN", "echo from-command", "gitlab.example.com", tok, "env:FH_TOKEN"},
		{"empty env falls to command", "FH_EMPTY", "printf ' from-command \\n'", "gitlab.example.com", "from-command", "command"},
		{"unset env falls to command", "FH_UNSET", "echo from-command", "", "from-command", "command"},
		{"glab", "FH_UNSET", "", "gitlab.example.com", "glab-token-value", "glab"},
		{"no env name", "", "", "gitlab.example.com", "glab-token-value", "glab"},
	}
	for _, tt := range tests {
		token, source, err := LoadToken(tt.env, tt.command, tt.host, "glab")
		if err != nil || token != tt.token || source != tt.source {
			t.Errorf("%s: got %q, %q, %v; want %q, %q", tt.name, token, source, err, tt.token, tt.source)
		}
	}
}

func TestLoadTokenErrors(t *testing.T) {
	fakeGlab(t, `echo `+tok+`; exit 3`)
	tests := []struct{ name, command, host string }{
		{"nothing configured", "", ""},
		{"command fails", "echo " + tok + "; echo " + tok + " >&2; exit 1", "gitlab.example.com"},
		{"command prints nothing", "true", "gitlab.example.com"},
		{"glab fails", "", "gitlab.example.com"},
		{"host looks like an option", "", "--help"},
	}
	for _, tt := range tests {
		token, source, err := LoadToken("FH_UNSET", tt.command, tt.host, "glab")
		if err == nil || token != "" || source != "" {
			t.Errorf("%s: got %q, %q, %v; want an error", tt.name, token, source, err)
		} else if strings.Contains(err.Error(), tok) {
			t.Errorf("%s: token in error: %v", tt.name, err)
		}
	}

	fakeGlab(t, "") // glab not installed
	if _, _, err := LoadToken("FH_UNSET", "", "gitlab.example.com", "glab"); err == nil {
		t.Error("no glab on PATH: want an error")
	}
}

func TestCleanEnv(t *testing.T) {
	environ := []string{
		"PATH=/bin",
		"GITLAB_TOKEN=" + tok,
		"OTHER_NAME=" + tok,
		"REMOTE=https://oauth2:" + tok + "@gitlab.example.com/x.git",
		"NAMED=harmless",
		"EMPTY=",
		"SHORT=abc",
		"CONTAINS_SHORT=xabcx",
		"HOME=/root",
	}
	got := CleanEnv(environ, []string{"GITLAB_TOKEN", "NAMED"}, []string{tok, "", "abc"})
	want := []string{"PATH=/bin", "EMPTY=", "CONTAINS_SHORT=xabcx", "HOME=/root"}
	if !slices.Equal(got, want) {
		t.Errorf("CleanEnv = %q, want %q", got, want)
	}
	if len(environ) != 9 || environ[1] != "GITLAB_TOKEN="+tok {
		t.Error("CleanEnv modified its input")
	}
}

func TestScrubber(t *testing.T) {
	s := NewScrubber("short", tok)
	hit := map[string]string{
		"raw":            "token is " + tok + ".",
		"base64 std":     base64.StdEncoding.EncodeToString([]byte(tok)),
		"base64 raw std": base64.RawStdEncoding.EncodeToString([]byte(tok)),
		"base64 url":     base64.URLEncoding.EncodeToString([]byte(tok)),
		"base64 raw url": base64.RawURLEncoding.EncodeToString([]byte(tok)),
		"hex":            hex.EncodeToString([]byte(tok)),
		"hex upper":      strings.ToUpper(hex.EncodeToString([]byte(tok))),
		"query escaped":  "https://x/?t=" + url.QueryEscape(tok),
		"path escaped":   "https://x/" + url.PathEscape(tok),
	}
	// Base64 of a longer string, at every alignment and tail length.
	for _, pre := range []string{"", "a", "ab", "abc"} {
		for _, post := range []string{"", "x", "xy", "xyz"} {
			plain := []byte(pre + tok + post)
			hit["embedded std "+pre+"|"+post] = base64.StdEncoding.EncodeToString(plain)
			hit["embedded url "+pre+"|"+post] = base64.RawURLEncoding.EncodeToString(plain)
		}
	}
	for name, data := range hit {
		if !s.Contains([]byte(data)) {
			t.Errorf("%s: not detected in %q", name, data)
		}
		err := s.Check("comment body", []byte(data))
		if !errors.Is(err, ErrSecret) || !strings.Contains(err.Error(), "comment body") || strings.Contains(err.Error(), tok) {
			t.Errorf("%s: Check = %v", name, err)
		}
	}
	for _, data := range []string{"", "nothing here", tok[:len(tok)-1], "a short value", base64.StdEncoding.EncodeToString([]byte("another secret entirely"))} {
		if s.Contains([]byte(data)) {
			t.Errorf("false positive on %q", data)
		}
		if err := s.Check("x", []byte(data)); err != nil {
			t.Errorf("Check(%q) = %v", data, err)
		}
	}
	if NewScrubber().Contains([]byte("anything")) || NewScrubber("", "1234567").Contains([]byte("1234567")) {
		t.Error("scrubber without usable values matched")
	}
}

func TestCheckFiles(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	write := func(dir, name, content string) {
		t.Helper()
		p := filepath.Join(dir, name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(root, "clean.txt", "hello")
	write(root, "sub/clean.txt", "hello")
	write(root, "sub/leak.txt", "x"+hex.EncodeToString([]byte(tok))+"x")
	write(root, "dir/deep/leak.bin", "\x00\x01"+tok+"\xff")
	write(outside, "secret.txt", tok)
	os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(root, "link-to-secret"))
	os.Symlink("/tmp/"+tok, filepath.Join(root, "link-with-secret-target"))
	os.Symlink(outside, filepath.Join(root, "outdir"))

	s := NewScrubber(tok)
	clean := [][]string{
		nil,
		{"clean.txt", "sub/clean.txt"},
		{"deleted.txt", "gone/too.txt"},
		{"link-to-secret"}, // only the target string is looked at
	}
	for _, paths := range clean {
		if err := s.CheckFiles(root, paths); err != nil {
			t.Errorf("CheckFiles(%q) = %v", paths, err)
		}
	}
	leaks := map[string][]string{
		"sub/leak.txt":            {"clean.txt", "sub/leak.txt", "dir/deep/leak.bin"},
		"dir/deep/leak.bin":       {"dir"},
		"link-with-secret-target": {"link-with-secret-target"},
	}
	for name, paths := range leaks {
		err := s.CheckFiles(root, paths)
		if !errors.Is(err, ErrSecret) || !strings.Contains(err.Error(), name) || strings.Contains(err.Error(), tok) {
			t.Errorf("CheckFiles(%q) = %v; want an error naming %s", paths, err, name)
		}
	}
	if err := s.CheckFiles(root, []string{"name-" + tok}); !errors.Is(err, ErrSecret) || strings.Contains(err.Error(), tok) {
		t.Errorf("secret in a file name: err = %v", err)
	}
	// A path through a symlink that leaves root is refused, not read.
	for _, p := range []string{"outdir/secret.txt", "../" + filepath.Base(outside) + "/secret.txt"} {
		if err := s.CheckFiles(root, []string{p}); err == nil || errors.Is(err, ErrSecret) {
			t.Errorf("CheckFiles(%q) = %v; want a path error", p, err)
		}
	}
}
