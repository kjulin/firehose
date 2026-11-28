// Package secrets loads the forge token and keeps it away from agents and out
// of anything firehose sends out.
package secrets

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path"
	"slices"
	"strings"
	"time"
)

// MinSecretLen is the length below which Scrubber ignores a value: shorter
// values would match unrelated data by chance.
const MinSecretLen = 8

// ErrSecret is wrapped by the errors of Scrubber.Check and CheckFiles.
var ErrSecret = errors.New("contains a secret value")

// tokenTimeout bounds the external commands LoadToken runs.
const tokenTimeout = 30 * time.Second

// LoadToken returns the forge token and where it came from. The first of
// these that applies decides: the environment variable envName if set and
// non-empty (source "env:<NAME>"); command, if not empty, run with `sh -c`
// (source "command"); the login of the forge's own CLI, cli being "glab" or
// "gh", if host is not empty and the CLI is on PATH (source is the CLI's
// name). Surrounding whitespace is trimmed. The error never contains the
// token or any command output.
func LoadToken(envName, command, host, cli string) (token, source string, err error) {
	if envName != "" {
		if v := strings.TrimSpace(os.Getenv(envName)); v != "" {
			return v, "env:" + envName, nil
		}
	}
	if command != "" {
		token, err = output("sh", "-c", command)
		if err != nil {
			return "", "", fmt.Errorf("secrets: token command: %w", err)
		}
		return token, "command", nil
	}
	var args []string
	switch cli {
	case "glab":
		args = []string{"config", "get", "token", "--host", host}
	case "gh":
		args = []string{"auth", "token", "--hostname", host}
	}
	if args != nil && host != "" && !strings.HasPrefix(host, "-") {
		if _, lookErr := exec.LookPath(cli); lookErr == nil {
			token, err = output(cli, args...)
			if err != nil {
				return "", "", fmt.Errorf("secrets: %s token for %s: %w", cli, host, err)
			}
			return token, cli, nil
		}
	}
	return "", "", errors.New("secrets: no forge token: set " + cmp.Or(envName, "the token environment variable") + ", configure a token command" + prefixIf(" or log in with ", cli))
}

func prefixIf(prefix, s string) string {
	if s == "" {
		return ""
	}
	return prefix + s
}

// output runs a command and returns its trimmed stdout. Its stderr goes to
// ours, so that prompts and diagnostics of the command stay visible without
// ever becoming part of an error value.
func output(name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), tokenTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stderr = os.Stderr
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return "", fmt.Errorf("exit status %d", exit.ExitCode())
		}
		return "", err
	}
	token := strings.TrimSpace(string(out))
	if token == "" {
		return "", errors.New("empty output")
	}
	return token, nil
}

// CleanEnv returns environ without the named variables and without any
// variable whose value equals one of secretValues, which catches the token
// exported under another name. A secret of at least MinSecretLen bytes also
// removes variables that merely contain it, such as a URL with the token
// embedded. Empty secret values are ignored.
func CleanEnv(environ []string, names []string, secretValues []string) []string {
	out := make([]string, 0, len(environ))
	for _, kv := range environ {
		k, v, _ := strings.Cut(kv, "=")
		if slices.Contains(names, k) || slices.ContainsFunc(secretValues, func(s string) bool {
			return s != "" && (v == s || len(s) >= MinSecretLen && strings.Contains(v, s))
		}) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// Scrubber detects secret values in outgoing data. It matches the raw value,
// its hex encoding, its URL-encoded forms and its base64 encodings (standard
// and URL alphabet, padded or not), including base64 of a longer string that
// contains the value. Values shorter than MinSecretLen are ignored.
type Scrubber struct{ needles [][]byte }

// NewScrubber returns a Scrubber for the given secret values.
func NewScrubber(values ...string) *Scrubber {
	s := &Scrubber{}
	add := func(n string) {
		if !slices.ContainsFunc(s.needles, func(b []byte) bool { return string(b) == n }) {
			s.needles = append(s.needles, []byte(n))
		}
	}
	for _, v := range values {
		if len(v) < MinSecretLen {
			continue
		}
		add(v)
		add(url.QueryEscape(v))
		add(url.PathEscape(v))
		h := hex.EncodeToString([]byte(v))
		add(h)
		add(strings.ToUpper(h))
		// Base64 works on groups of three bytes, so the encoding of a value
		// inside a longer string depends on its offset modulo 3. For each
		// offset, keep the characters determined by the value alone: drop
		// the leading ones shared with preceding bytes and a trailing one
		// shared with following bytes (or with padding).
		for off, lead := range []int{0, 2, 3} {
			for _, enc := range []*base64.Encoding{base64.RawStdEncoding, base64.RawURLEncoding} {
				e := enc.EncodeToString(append(make([]byte, off), v...))[lead:]
				if (off+len(v))%3 != 0 {
					e = e[:len(e)-1]
				}
				add(e)
			}
		}
	}
	return s
}

// Contains reports whether data contains a secret in any known encoding.
func (s *Scrubber) Contains(data []byte) bool {
	return slices.ContainsFunc(s.needles, func(n []byte) bool { return bytes.Contains(data, n) })
}

// Check returns an error naming what, and not the secret, if data contains a
// secret. The error wraps ErrSecret.
func (s *Scrubber) Check(what string, data []byte) error {
	if s.Contains(data) {
		return fmt.Errorf("secrets: %s %w", what, ErrSecret)
	}
	return nil
}

// CheckFiles checks the files at paths (relative to root) and returns an
// error naming the first one that contains a secret. Paths that do not exist
// are deletions and are skipped. No symlink is followed: a symlink is checked
// by its target string, and a path leading out of root through one is an
// error. A directory is checked recursively. File names are checked too.
func (s *Scrubber) CheckFiles(root string, paths []string) error {
	r, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer r.Close()
	for _, p := range paths {
		if err := s.checkFile(r, p); err != nil {
			return err
		}
	}
	return nil
}

func (s *Scrubber) checkFile(r *os.Root, p string) error {
	if s.Contains([]byte(p)) {
		return fmt.Errorf("secrets: a changed file name %w", ErrSecret)
	}
	fi, err := r.Lstat(p)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("secrets: check %s: %w", p, err)
	case fi.Mode()&fs.ModeSymlink != 0:
		target, err := r.Readlink(p)
		if err != nil {
			return fmt.Errorf("secrets: check %s: %w", p, err)
		}
		return s.Check(p, []byte(target))
	case fi.IsDir():
		d, err := r.Open(p)
		if err != nil {
			return fmt.Errorf("secrets: check %s: %w", p, err)
		}
		names, err := d.Readdirnames(-1)
		d.Close()
		if err != nil {
			return fmt.Errorf("secrets: check %s: %w", p, err)
		}
		slices.Sort(names)
		for _, name := range names {
			if err := s.checkFile(r, path.Join(p, name)); err != nil {
				return err
			}
		}
	case fi.Mode().IsRegular():
		data, err := r.ReadFile(p)
		if err != nil {
			return fmt.Errorf("secrets: check %s: %w", p, err)
		}
		return s.Check(p, data)
	}
	return nil
}
