package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/kjulin/firehose/internal/forge"
)

// passEnv is the allowlist of variables git inherits from the harness.
// Everything else (the forge token in particular, and any GIT_* override)
// is dropped.
var passEnv = []string{
	"PATH", "HOME", "TMPDIR", "SSH_AUTH_SOCK",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY",
	"http_proxy", "https_proxy", "no_proxy", "all_proxy",
	"SSL_CERT_FILE", "SSL_CERT_DIR", "GIT_SSL_CAINFO", "GIT_SSL_CAPATH",
}

// safeConfig is applied to every git invocation with command-line precedence
// (via GIT_CONFIG_COUNT), so repository config cannot override it.
var safeConfig = [][2]string{
	{"core.hooksPath", "/dev/null"},
	{"core.fsmonitor", "false"},
	{"core.askPass", ""},
	{"credential.helper", ""},
	{"protocol.file.allow", "user"},
	{"diff.external", ""},
	{"submodule.recurse", "false"},
	{"commit.gpgSign", "false"},
}

// gitEnv builds the complete environment of a git process. Configuration,
// including the auth header, travels in GIT_CONFIG_KEY_n/GIT_CONFIG_VALUE_n so
// that the secret never shows up in argv (`ps`) and is never written to disk.
// The header is scoped to the remote URL (http.<url>.extraHeader), so git
// sends it to that remote only; it is unused for non-HTTP remotes.
func gitEnv(remote forge.GitRemote, extra ...string) []string {
	env := []string{
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_LITERAL_PATHSPECS=1",
		"LC_ALL=C",
	}
	for _, k := range passEnv {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	cfg := safeConfig
	if remote.AuthHeader != "" && isHTTP(remote.URL) {
		cfg = append(cfg[:len(cfg):len(cfg)], [2]string{"http." + remote.URL + ".extraHeader", remote.AuthHeader})
	}
	env = append(env, "GIT_CONFIG_COUNT="+strconv.Itoa(len(cfg)))
	for i, kv := range cfg {
		n := strconv.Itoa(i)
		env = append(env, "GIT_CONFIG_KEY_"+n+"="+kv[0], "GIT_CONFIG_VALUE_"+n+"="+kv[1])
	}
	return append(env, extra...)
}

func isHTTP(u string) bool {
	return strings.HasPrefix(u, "https://") || strings.HasPrefix(u, "http://")
}

// checkRemote rejects remotes that would put a credential on disk or in argv,
// or that git could parse as an option.
func checkRemote(remote forge.GitRemote) error {
	if remote.URL == "" || strings.HasPrefix(remote.URL, "-") {
		return errors.New("workspace: invalid remote URL")
	}
	if u, err := url.Parse(remote.URL); err == nil && u.User != nil {
		if _, pw := u.User.Password(); pw || isHTTP(remote.URL) {
			return errors.New("workspace: remote URL must not contain credentials")
		}
	}
	if strings.ContainsAny(remote.AuthHeader, "\r\n") {
		return errors.New("workspace: invalid auth header")
	}
	return nil
}

// scrub removes the auth header and its credential from text.
func scrub(text string, remote forge.GitRemote) string {
	h := remote.AuthHeader
	if h == "" {
		return text
	}
	secrets := []string{h}
	if _, v, ok := strings.Cut(h, ":"); ok {
		v = strings.TrimSpace(v)
		secrets = append(secrets, v)
		if f := strings.Fields(v); len(f) > 1 {
			secrets = append(secrets, f[len(f)-1])
		}
	}
	for _, s := range secrets {
		if s != "" {
			text = strings.ReplaceAll(text, s, "[redacted]")
		}
	}
	return text
}

// capBuf keeps the first max bytes written to it and drops the rest.
type capBuf struct {
	bytes.Buffer
	max int
}

func (c *capBuf) Write(p []byte) (int, error) {
	if room := c.max - c.Len(); room > 0 {
		c.Buffer.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}

// gitCmd describes one git invocation.
type gitCmd struct {
	dir    string          // working directory
	env    []string        // extra environment (GIT_DIR, identity, ...)
	remote forge.GitRemote // auth for network commands; also what errors are scrubbed of
	stdin  []byte
	limit  int // cap on captured stdout; 0 means maxOutput
}

const (
	maxOutput = 64 << 20
	maxStderr = 8 << 10
)

func (g gitCmd) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = g.dir
	cmd.Env = gitEnv(g.remote, g.env...)
	cmd.WaitDelay = 5 * time.Second
	if g.stdin != nil {
		cmd.Stdin = bytes.NewReader(g.stdin)
	}
	return cmd
}

// run executes git and returns its stdout. On failure the error carries the
// scrubbed stderr; stdout is still returned.
func (g gitCmd) run(ctx context.Context, args ...string) ([]byte, error) {
	cmd := g.command(ctx, args...)
	stdout := &capBuf{max: g.limit}
	if stdout.max == 0 {
		stdout.max = maxOutput
	}
	stderr := &capBuf{max: maxStderr}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		msg := scrub(strings.TrimSpace(stderr.String()), g.remote)
		return stdout.Bytes(), fmt.Errorf("git %s: %w: %s", args[0], err, msg)
	}
	return stdout.Bytes(), nil
}

// text is run with the output trimmed.
func (g gitCmd) text(ctx context.Context, args ...string) (string, error) {
	out, err := g.run(ctx, args...)
	return strings.TrimSpace(string(out)), err
}

// checkRev rejects revisions git could parse as an option.
func checkRev(revs ...string) error {
	for _, r := range revs {
		if r == "" || strings.HasPrefix(r, "-") || strings.ContainsAny(r, "\x00\n") {
			return fmt.Errorf("workspace: invalid revision %q", r)
		}
	}
	return nil
}
