package claudecode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kjulin/firehose/internal/runner"
)

var schema = json.RawMessage(`{"type":"object","properties":{"number":{"type":"integer"},"summary":{"type":"string"}},"required":["number","summary"],"additionalProperties":false}`)

// flag returns the value following name in argv.
func flag(t *testing.T, argv []string, name string) string {
	t.Helper()
	i := slices.Index(argv, name)
	if i < 0 || i+1 >= len(argv) {
		t.Fatalf("flag %s missing in %q", name, argv)
	}
	return argv[i+1]
}

type settings struct {
	DisableAllHooks bool `json:"disableAllHooks"`
	Permissions     struct {
		DefaultMode   string   `json:"defaultMode"`
		DisableBypass string   `json:"disableBypassPermissionsMode"`
		Allow         []string `json:"allow"`
		Deny          []string `json:"deny"`
	} `json:"permissions"`
	Sandbox *struct {
		Enabled                  bool     `json:"enabled"`
		FailIfUnavailable        bool     `json:"failIfUnavailable"`
		AllowUnsandboxedCommands *bool    `json:"allowUnsandboxedCommands"`
		AutoAllowBashIfSandboxed bool     `json:"autoAllowBashIfSandboxed"`
		ExcludedCommands         []string `json:"excludedCommands"`
		Filesystem               struct {
			AllowWrite []string `json:"allowWrite"`
			DenyRead   []string `json:"denyRead"`
			AllowRead  []string `json:"allowRead"`
		} `json:"filesystem"`
		Network struct {
			AllowedDomains      []string `json:"allowedDomains"`
			StrictAllowlist     bool     `json:"strictAllowlist"`
			AllowAllUnixSockets bool     `json:"allowAllUnixSockets"`
		} `json:"network"`
		Credentials struct {
			EnvVars []struct{ Name, Mode string } `json:"envVars"`
		} `json:"credentials"`
	} `json:"sandbox"`
}

func parseSettings(t *testing.T, argv []string) settings {
	t.Helper()
	var s settings
	if err := json.Unmarshal([]byte(flag(t, argv, "--settings")), &s); err != nil {
		t.Fatal(err)
	}
	return s
}

// checkIsolation asserts what both profiles need to keep a hostile checkout
// and the user's own setup from configuring the agent.
func checkIsolation(t *testing.T, argv []string, s settings) {
	t.Helper()
	for _, f := range []string{"-p", "--verbose", "--strict-mcp-config", "--restricted", "--no-session-persistence", "--disable-slash-commands"} {
		if !slices.Contains(argv, f) {
			t.Errorf("missing %s", f)
		}
	}
	for name, want := range map[string]string{
		"--output-format": "stream-json", "--setting-sources": "", "--permission-mode": "dontAsk",
		"--permission-prompts": "none", "--disallowedTools": "mcp__*", "--json-schema": string(schema),
	} {
		if got := flag(t, argv, name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	for _, bad := range []string{"--dangerously-skip-permissions", "--allow-dangerously-skip-permissions", "--mcp-config", "--plugin-dir", "--allowedTools"} {
		if slices.Contains(argv, bad) {
			t.Errorf("unexpected %s", bad)
		}
	}
	if !s.DisableAllHooks || s.Permissions.DefaultMode != "dontAsk" || s.Permissions.DisableBypass != "disable" {
		t.Errorf("settings do not lock hooks and permission mode: %+v", s)
	}
	for _, d := range []string{"WebFetch", "WebSearch", "Agent", "Task"} {
		if !slices.Contains(s.Permissions.Deny, d) {
			t.Errorf("deny rule %s missing", d)
		}
	}
}

func TestArgsReadOnly(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	d := New("claude")
	task := runner.Task{Prompt: "SECRET PROMPT", Dir: "/work/run", Schema: schema, Model: "sonnet", Effort: "high", Budget: 1.5}
	argv, err := d.Args(task)
	if err != nil {
		t.Fatal(err)
	}
	s := parseSettings(t, argv)
	checkIsolation(t, argv, s)
	if argv[0] != "claude" || !slices.Contains(argv, "--safe-mode") || slices.Contains(argv, "--bare") {
		t.Errorf("argv = %q", argv)
	}
	if got := flag(t, argv, "--tools"); got != "Read,Grep,Glob" {
		t.Errorf("--tools = %q", got)
	}
	if flag(t, argv, "--model") != "sonnet" || flag(t, argv, "--effort") != "high" || flag(t, argv, "--max-budget-usd") != "1.5" {
		t.Errorf("model/effort/budget not passed: %q", argv)
	}
	if s.Sandbox != nil || len(s.Permissions.Allow) != 0 {
		t.Errorf("read-only must not enable a shell sandbox or allow rules: %+v", s)
	}
	for _, d := range []string{"Bash", "Edit", "Write", "NotebookEdit"} {
		if !slices.Contains(s.Permissions.Deny, d) {
			t.Errorf("deny rule %s missing", d)
		}
	}
	if strings.Contains(strings.Join(argv, "\x00"), "SECRET PROMPT") {
		t.Error("the prompt must not be in argv")
	}
	if slices.Contains(argv, "--add-dir") {
		t.Error("read-only must not add directories")
	}

	bare := true
	d.ForceBare = &bare
	argv, _ = d.Args(runner.Task{Dir: "/work/run", Schema: schema})
	checkIsolation(t, argv, parseSettings(t, argv))
	if !slices.Contains(argv, "--bare") || slices.Contains(argv, "--safe-mode") {
		t.Errorf("bare argv = %q", argv)
	}
	for _, f := range []string{"--model", "--effort", "--max-budget-usd"} {
		if slices.Contains(argv, f) {
			t.Errorf("%s passed although unset", f)
		}
	}
}

func TestArgsSandboxedFull(t *testing.T) {
	cfg := t.TempDir()
	creds := filepath.Join(cfg, ".credentials.json")
	if err := os.WriteFile(creds, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	t.Setenv("SSH_AUTH_SOCK", "")

	d := New("claude")
	d.StripEnv = []string{"GITLAB_TOKEN"}
	task := runner.Task{
		Dir: "/work/run", Schema: schema, Access: runner.SandboxedFull,
		Sandbox: runner.SandboxPolicy{
			WritePaths:   []string{"/work/run/repo", "/work/run/context", "/elsewhere/scratch"},
			DenyRead:     []string{"/home/u/.config/glab-cli", "/home/u/.ssh"},
			NetworkAllow: []string{"proxy.golang.org"},
		},
	}
	argv, err := d.Args(task)
	if err != nil {
		t.Fatal(err)
	}
	s := parseSettings(t, argv)
	checkIsolation(t, argv, s)
	if got := flag(t, argv, "--tools"); got != "Bash,Read,Edit,Write,Grep,Glob" {
		t.Errorf("--tools = %q", got)
	}
	if got := flag(t, argv, "--add-dir"); got != "/elsewhere/scratch" || strings.Count(strings.Join(argv, " "), "--add-dir") != 1 {
		t.Errorf("--add-dir must name exactly the write paths outside Dir: %q", argv)
	}

	sb := s.Sandbox
	if sb == nil {
		t.Fatal("no sandbox settings")
	}
	if !sb.Enabled || !sb.FailIfUnavailable || sb.AllowUnsandboxedCommands == nil || *sb.AllowUnsandboxedCommands {
		t.Errorf("sandbox must be on, required, with no unsandboxed escape: %+v", sb)
	}
	if !sb.AutoAllowBashIfSandboxed || sb.ExcludedCommands == nil || len(sb.ExcludedCommands) != 0 {
		t.Errorf("bash must run sandboxed without prompts and without exclusions: %+v", sb)
	}
	if !slices.Equal(sb.Filesystem.AllowWrite, task.Sandbox.WritePaths) {
		t.Errorf("allowWrite = %q", sb.Filesystem.AllowWrite)
	}
	wantDeny := append(slices.Clone(task.Sandbox.DenyRead), creds)
	if !slices.Equal(sb.Filesystem.DenyRead, wantDeny) {
		t.Errorf("denyRead = %q, want %q", sb.Filesystem.DenyRead, wantDeny)
	}
	for _, p := range wantDeny {
		for _, rule := range []string{"Read(/" + p + ")", "Read(/" + p + "/**)"} {
			if !slices.Contains(s.Permissions.Deny, rule) {
				t.Errorf("deny rule %s missing", rule)
			}
		}
	}
	if !slices.Equal(sb.Network.AllowedDomains, []string{"proxy.golang.org"}) || !sb.Network.StrictAllowlist || sb.Network.AllowAllUnixSockets {
		t.Errorf("network = %+v", sb.Network)
	}
	wantAllow := []string{"Edit(//work/run/repo/**)", "Edit(//work/run/context/**)", "Edit(//elsewhere/scratch/**)"}
	if !slices.Equal(s.Permissions.Allow, wantAllow) {
		t.Errorf("allow = %q, want %q", s.Permissions.Allow, wantAllow)
	}
	for _, d := range []string{"Bash", "Edit", "Write"} {
		if slices.Contains(s.Permissions.Deny, d) {
			t.Errorf("%s must not be denied outright for the steward", d)
		}
	}
	var hidden []string
	for _, e := range sb.Credentials.EnvVars {
		if e.Mode != "deny" {
			t.Errorf("env %s mode %q", e.Name, e.Mode)
		}
		hidden = append(hidden, e.Name)
	}
	for _, name := range []string{"ANTHROPIC_API_KEY", "GITLAB_TOKEN"} {
		if !slices.Contains(hidden, name) {
			t.Errorf("%s not hidden from sandboxed commands", name)
		}
	}

	// No network: the allowlist is an explicit empty list, not absent.
	task.Sandbox.NetworkAllow = nil
	argv, _ = d.Args(task)
	if !strings.Contains(flag(t, argv, "--settings"), `"allowedDomains":[]`) {
		t.Error("empty allowlist must be passed as []")
	}

	d.AllowUnixSockets = true
	argv, _ = d.Args(task)
	if s := parseSettings(t, argv); !s.Sandbox.Network.AllowAllUnixSockets {
		t.Error("AllowUnixSockets not passed")
	}
}

func TestArgsErrors(t *testing.T) {
	d := New("claude")
	ok := runner.Task{Dir: "/work/run", Schema: schema, Access: runner.SandboxedFull}
	for name, mod := range map[string]func(*runner.Task){
		"relative dir":        func(t *runner.Task) { t.Dir = "run" },
		"no schema":           func(t *runner.Task) { t.Schema = nil },
		"bad schema":          func(t *runner.Task) { t.Schema = json.RawMessage(`{"type":`) },
		"unknown effort":      func(t *runner.Task) { t.Effort = "extreme" },
		"negative budget":     func(t *runner.Task) { t.Budget = -1 },
		"unknown access":      func(t *runner.Task) { t.Access = 7 },
		"relative write path": func(t *runner.Task) { t.Sandbox.WritePaths = []string{"repo"} },
		"unclean deny path":   func(t *runner.Task) { t.Sandbox.DenyRead = []string{"/a/../b"} },
		"pattern in path":     func(t *runner.Task) { t.Sandbox.DenyRead = []string{"/a/**"} },
		"rule break in path":  func(t *runner.Task) { t.Sandbox.WritePaths = []string{"/a) Bash(x"} },
		"root as write path":  func(t *runner.Task) { t.Sandbox.WritePaths = []string{"/"} },
		"empty network host":  func(t *runner.Task) { t.Sandbox.NetworkAllow = []string{" "} },
	} {
		task := ok
		mod(&task)
		if _, err := d.Args(task); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if _, err := d.Args(ok); err != nil {
		t.Errorf("baseline: %v", err)
	}
}

// fakeClaude writes a shell script standing in for the claude binary. What it
// does is chosen per test through FAKE_* environment variables.
func fakeClaude(t *testing.T) (bin, out string) {
	t.Helper()
	out = t.TempDir()
	bin = filepath.Join(out, "claude")
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then echo "9.9.9 (Fake Claude)"; exit 0; fi
cat > "$FAKE_OUT/stdin"
pwd > "$FAKE_OUT/cwd"
for a in "$@"; do printf '%s\n' "$a"; done > "$FAKE_OUT/args"
echo "${FAKE_NAMED-unset}|${FAKE_VALUED-unset}|${FAKE_KEPT-unset}|${CLAUDE_CODE_MESSAGING_TOKEN-unset}" > "$FAKE_OUT/env"
echo "${GOCACHE-unset}|${CLAUDE_CODE_TMPDIR-unset}|${XDG_CACHE_HOME-unset}" > "$FAKE_OUT/cache"
[ -d "${GOCACHE%/*}" ] && echo yes > "$FAKE_OUT/cache-exists"
if [ -n "$FAKE_HANG" ]; then
  trap '' TERM
  sleep 300 &
  echo $! > "$FAKE_OUT/child.pid"
  [ -n "$FAKE_TRANSCRIPT" ] && cat "$FAKE_TRANSCRIPT"
  sleep 300
fi
[ -n "$FAKE_TRANSCRIPT" ] && cat "$FAKE_TRANSCRIPT"
[ -n "$FAKE_STDERR" ] && printf '%s\n' "$FAKE_STDERR" >&2
exit "${FAKE_EXIT:-0}"
`
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_OUT", out)
	return bin, out
}

const (
	initRO      = `{"type":"system","subtype":"init","tools":["Glob","Grep","Read","StructuredOutput"],"mcp_servers":[],"permissionMode":"dontAsk","sandbox_enabled":false}`
	initFull    = `{"type":"system","subtype":"init","tools":["Bash","Edit","Glob","Grep","Read","StructuredOutput","Write"],"mcp_servers":[],"permissionMode":"dontAsk","sandbox_enabled":true}`
	resultOK    = `{"type":"result","subtype":"success","is_error":false,"result":"{\"number\":1,\"summary\":\"s\"}","structured_output":{"number":1,"summary":"s"},"total_cost_usd":0.25,"usage":{"input_tokens":10,"cache_creation_input_tokens":100,"cache_read_input_tokens":1000,"output_tokens":7}}`
	resultNoOut = `{"type":"result","subtype":"success","is_error":false,"result":"I can't help with that.","stop_reason":"end_turn","total_cost_usd":0.01,"usage":{"input_tokens":5,"output_tokens":6}}`
	resultAPI   = `{"type":"result","subtype":"success","is_error":true,"terminal_reason":"api_error","api_error_status":401,"result":"Invalid API key · Fix external API key","total_cost_usd":0}`
	resultMoney = `{"type":"result","subtype":"error_max_budget_usd","is_error":true,"terminal_reason":"budget_exhausted","errors":["Reached maximum budget ($0.5)"],"total_cost_usd":0.51}`
)

// transcript writes lines to a file and points the fake at it.
func transcript(t *testing.T, lines ...string) {
	t.Helper()
	f := filepath.Join(t.TempDir(), "transcript.jsonl")
	if err := os.WriteFile(f, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_TRANSCRIPT", f)
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestRunSuccess(t *testing.T) {
	bin, out := fakeClaude(t)
	dir := t.TempDir()
	// The recorded transcript of a real read-only run, with its paths moved to dir.
	real := strings.ReplaceAll(read(t, "testdata/readonly_success.jsonl"), "/work/run", dir)
	huge := `{"type":"user","message":{"role":"user","content":"` + strings.Repeat("x", 3<<20) + `"}}`
	transcript(t, huge, strings.TrimSpace(real))

	t.Setenv("FAKE_NAMED", "by-name")
	t.Setenv("FAKE_VALUED", "s3cr3t-value")
	t.Setenv("FAKE_KEPT", "kept")
	t.Setenv("CLAUDE_CODE_MESSAGING_TOKEN", "outer-session")
	d := New(bin)
	d.StripEnv = []string{"FAKE_NAMED"}
	d.StripVals = []string{"s3cr3t-value"}

	prompt := "line one\nline \"two\" with $HOME and --flags\n"
	log := filepath.Join(t.TempDir(), "transcript.log")
	act := make(chan runner.Activity, 16)
	res, err := d.Run(context.Background(), runner.Task{
		Role: runner.RoleReviewer, Prompt: prompt, Dir: dir, Schema: schema, LogPath: log,
	}, act)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Number  int
		Summary string
	}
	if err := json.Unmarshal(res.Output, &got); err != nil || got.Number != 4217 || got.Summary == "" {
		t.Errorf("output = %s (%v)", res.Output, err)
	}
	if res.Usage.CostUSD <= 0 || res.Usage.InputTokens <= 0 || res.Usage.OutputTokens <= 0 {
		t.Errorf("usage = %+v", res.Usage)
	}
	if got := read(t, filepath.Join(out, "stdin")); got != prompt {
		t.Errorf("stdin = %q", got)
	}
	if strings.Contains(read(t, filepath.Join(out, "args")), "line one") {
		t.Error("prompt leaked into argv")
	}
	if got := strings.TrimSpace(read(t, filepath.Join(out, "cwd"))); got != dir {
		t.Errorf("cwd = %q, want %q", got, dir)
	}
	if got := strings.TrimSpace(read(t, filepath.Join(out, "env"))); got != "unset|unset|kept|unset" {
		t.Errorf("child env = %q", got)
	}
	st, err := os.Stat(log)
	if err != nil || st.Mode().Perm() != 0o600 || st.Size() < 3<<20 {
		t.Errorf("transcript log: %v %v", st, err)
	}
	if !strings.HasSuffix(strings.TrimSpace(read(t, log)), strings.TrimSpace(real)) {
		t.Error("transcript log is not the raw stream")
	}

	close(act)
	var tool, text []string
	for a := range act {
		if a.Kind == "tool" {
			tool = append(tool, a.Text)
		} else {
			text = append(text, a.Text)
		}
	}
	if !slices.Equal(tool, []string{"reading repo/hello.txt"}) {
		t.Errorf("tool activity = %q", tool)
	}
	if len(text) != 1 || strings.Contains(text[0], "\n") {
		t.Errorf("text activity = %q", text)
	}
}

func TestRunActivityNeverBlocks(t *testing.T) {
	bin, _ := fakeClaude(t)
	transcript(t, strings.TrimSpace(read(t, "testdata/readonly_success.jsonl")))
	task := runner.Task{Dir: t.TempDir(), Schema: schema}
	for name, act := range map[string]chan runner.Activity{"nil": nil, "unread": make(chan runner.Activity)} {
		if _, err := New(bin).Run(context.Background(), task, act); err != nil {
			t.Errorf("%s channel: %v", name, err)
		}
	}
}

func TestToolLines(t *testing.T) {
	s := &stream{task: runner.Task{Dir: "/work/run"}}
	long := "go test ./...   \n  && echo " + strings.Repeat("y", 200)
	for want, in := range map[string]struct {
		name  string
		input map[string]any
	}{
		"reading repo/a.go":      {"Read", map[string]any{"file_path": "/work/run/repo/a.go"}},
		"reading /etc/passwd":    {"Read", map[string]any{"file_path": "/etc/passwd"}},
		"editing repo/a.go":      {"Edit", map[string]any{"file_path": "/work/run/repo/a.go"}},
		"writing context/x":      {"Write", map[string]any{"file_path": "/work/run/context/x"}},
		`searching "func \"x\""`: {"Grep", map[string]any{"pattern": `func "x"`}},
		`searching "**/*.go"`:    {"Glob", map[string]any{"pattern": "**/*.go"}},
		"$ ls -la repo":          {"Bash", map[string]any{"command": "ls -la\trepo"}},
		"TodoWrite":              {"TodoWrite", map[string]any{}},
	} {
		if got := s.toolLine(in.name, in.input); got != want {
			t.Errorf("%s: %q, want %q", in.name, got, want)
		}
	}
	got := s.toolLine("Bash", map[string]any{"command": long})
	if n := len([]rune(got)); n != 122 || !strings.HasPrefix(got, "$ go test ./... && echo yyy") || !strings.HasSuffix(got, "…") {
		t.Errorf("long command: %d runes: %q", n, got)
	}
}

func TestRunFailures(t *testing.T) {
	cases := []struct {
		name   string
		lines  []string
		exit   string
		stderr string
		access runner.Access
		want   error
		detail string
		cost   float64
	}{
		{name: "is_error", lines: []string{initRO, resultAPI}, exit: "1", want: ErrAgent, detail: "Invalid API key"},
		{name: "budget", lines: []string{initRO, resultMoney}, exit: "1", want: ErrBudget, detail: "Reached maximum budget", cost: 0.51},
		{name: "no structured output", lines: []string{initRO, resultNoOut}, want: ErrNoOutput, detail: "I can't help with that.", cost: 0.01},
		{name: "non-zero exit", lines: []string{initRO}, exit: "3", stderr: "fatal: boom", want: ErrExit, detail: "fatal: boom"},
		{name: "no result event", lines: []string{initRO}, want: ErrNoOutput, detail: "without a result event"},
		{name: "extra tool", lines: []string{strings.Replace(initRO, `"Read"`, `"Read","Bash"`, 1), resultOK}, want: ErrIsolation, detail: `"Bash"`},
		{name: "mcp server", lines: []string{strings.Replace(initRO, `"mcp_servers":[]`, `"mcp_servers":[{"name":"x"}]`, 1), resultOK}, want: ErrIsolation, detail: "MCP"},
		{name: "permission mode", lines: []string{strings.Replace(initRO, "dontAsk", "default", 1), resultOK}, want: ErrIsolation, detail: "dontAsk"},
		{name: "sandbox off", lines: []string{strings.Replace(initFull, `"sandbox_enabled":true`, `"sandbox_enabled":false`, 1), resultOK}, access: runner.SandboxedFull, want: ErrIsolation, detail: "sandbox is not enabled"},
		{name: "sandbox on", lines: []string{initFull, resultOK}, access: runner.SandboxedFull, cost: 0.25},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			bin, _ := fakeClaude(t)
			transcript(t, c.lines...)
			t.Setenv("FAKE_EXIT", c.exit)
			t.Setenv("FAKE_STDERR", c.stderr)
			d := New(bin)
			d.probe = func() (bool, string) { return true, "stub" }
			res, err := d.Run(context.Background(), runner.Task{Dir: t.TempDir(), Schema: schema, Access: c.access, Budget: 0.5}, nil)
			if !errors.Is(err, c.want) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
			if err != nil && !strings.Contains(err.Error(), c.detail) {
				t.Errorf("err = %q, want it to mention %q", err, c.detail)
			}
			if err != nil && res.Output != nil {
				t.Errorf("output returned with error: %s", res.Output)
			}
			if res.Usage.CostUSD != c.cost {
				t.Errorf("cost = %v, want %v", res.Usage.CostUSD, c.cost)
			}
			if c.name == "sandbox on" && res.Usage.InputTokens != 1110 {
				t.Errorf("input tokens = %d, want all three input counters summed", res.Usage.InputTokens)
			}
		})
	}
}

func TestRunRefusesWithoutSandbox(t *testing.T) {
	bin, out := fakeClaude(t)
	transcript(t, initFull, resultOK)
	d := New(bin)
	d.probe = func() (bool, string) { return false, "bwrap not found" }
	_, err := d.Run(context.Background(), runner.Task{Dir: t.TempDir(), Schema: schema, Access: runner.SandboxedFull}, nil)
	if !errors.Is(err, ErrSandbox) || !strings.Contains(err.Error(), "bwrap not found") {
		t.Errorf("err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(out, "args")); err == nil {
		t.Error("claude was started although the sandbox is unavailable")
	}
}

func TestRunBinaryNotFound(t *testing.T) {
	d := New(filepath.Join(t.TempDir(), "no-such-claude"))
	if _, err := d.Run(context.Background(), runner.Task{Dir: t.TempDir(), Schema: schema}, nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("Run: %v", err)
	}
	if _, err := d.Check(context.Background()); !errors.Is(err, ErrNotFound) {
		t.Errorf("Check: %v", err)
	}
}

// alive reports whether pid is a running process (not gone, not a zombie).
func alive(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return true // no procfs: trust kill(0)
	}
	i := strings.LastIndexByte(string(stat), ')')
	return i < 0 || !strings.HasPrefix(string(stat[i+1:]), " Z")
}

func TestRunTimeoutKillsProcessGroup(t *testing.T) {
	defer func(d time.Duration) { killGrace = d }(killGrace)
	killGrace = 200 * time.Millisecond

	for name, cancelParent := range map[string]bool{"timeout": false, "cancel": true} {
		t.Run(name, func(t *testing.T) {
			bin, out := fakeClaude(t)
			transcript(t, initRO)
			t.Setenv("FAKE_HANG", "1") // ignores SIGTERM, and so does its child
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			task := runner.Task{Dir: t.TempDir(), Schema: schema, Timeout: 500 * time.Millisecond}
			if cancelParent {
				task.Timeout = time.Minute
				time.AfterFunc(500*time.Millisecond, cancel)
			}
			start := time.Now()
			_, err := New(bin).Run(ctx, task, nil)
			if cancelParent && !errors.Is(err, context.Canceled) || !cancelParent && !errors.Is(err, ErrTimeout) {
				t.Fatalf("err = %v", err)
			}
			if took := time.Since(start); took > 10*time.Second {
				t.Errorf("took %s", took)
			}
			pid, err := strconv.Atoi(strings.TrimSpace(read(t, filepath.Join(out, "child.pid"))))
			if err != nil {
				t.Fatal(err)
			}
			for i := 0; alive(pid); i++ {
				if i > 50 {
					t.Fatalf("grandchild %d survived", pid)
				}
				time.Sleep(50 * time.Millisecond)
			}
		})
	}
}

func TestRunStopsLingeringProcessAfterResult(t *testing.T) {
	defer func(k, r time.Duration) { killGrace, resultGrace = k, r }(killGrace, resultGrace)
	killGrace, resultGrace = 100*time.Millisecond, 200*time.Millisecond

	bin, _ := fakeClaude(t)
	transcript(t, initRO, resultOK)
	t.Setenv("FAKE_HANG", "1")
	res, err := New(bin).Run(context.Background(), runner.Task{Dir: t.TempDir(), Schema: schema}, nil)
	if err != nil || string(res.Output) != `{"number":1,"summary":"s"}` {
		t.Errorf("a result followed by a hang must still be a result: %s %v", res.Output, err)
	}
}

func TestCheck(t *testing.T) {
	bin, _ := fakeClaude(t)
	d := New(bin)
	d.probe = func() (bool, string) { return false, "no bwrap" }
	h, err := d.Check(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if h.Version != "9.9.9 (Fake Claude)" || h.Mode != ModeRestricted || h.SandboxOK || h.SandboxDetail != "no bwrap" {
		t.Errorf("health = %+v", h)
	}
	bare := true
	d.ForceBare = &bare
	if h, _ := d.Check(context.Background()); h.Mode != ModeBare {
		t.Errorf("mode = %q", h.Mode)
	}
	if d.Name() != "claude-code" {
		t.Errorf("name = %q", d.Name())
	}
}

// A scratch directory is writable for sandboxed commands only: no edit rule
// and no extra working directory for the file tools.
func TestScratchPaths(t *testing.T) {
	d := New("claude")
	task := runner.Task{
		Role: runner.RoleSteward, Dir: "/work/run", Schema: schema, Access: runner.SandboxedFull,
		Sandbox: runner.SandboxPolicy{WritePaths: []string{"/work/run/repo"}},
	}
	argv, err := d.args(task, []string{"/tmp/fh/cache"})
	if err != nil {
		t.Fatal(err)
	}
	s := parseSettings(t, argv)
	if want := []string{"/work/run/repo", "/tmp/fh/cache"}; !slices.Equal(s.Sandbox.Filesystem.AllowWrite, want) {
		t.Errorf("allowWrite = %q, want %q", s.Sandbox.Filesystem.AllowWrite, want)
	}
	if strings.Contains(strings.Join(s.Permissions.Allow, " "), "cache") || slices.Contains(argv, "--add-dir") {
		t.Errorf("scratch path leaked to the file tools: allow %q, argv %q", s.Permissions.Allow, argv)
	}
	if _, err := d.args(task, []string{"/tmp/fh/ca*che"}); err == nil {
		t.Error("a scratch path with pattern characters must be rejected")
	}
	for _, kv := range cacheEnv("/tmp/fh/cache") {
		if _, v, _ := strings.Cut(kv, "="); !strings.HasPrefix(v, "/tmp/fh/cache") {
			t.Errorf("%s points outside the cache directory", kv)
		}
	}
}

// Run gives a sandboxed agent a cache directory inside its private temp
// directory, allows sandboxed writes to it, and removes it afterwards. A
// read-only agent gets none.
func TestRunBuildCache(t *testing.T) {
	bin, out := fakeClaude(t)
	t.Setenv("GOCACHE", "/home/u/.cache/go-build")
	t.Setenv("XDG_CACHE_HOME", "/home/u/.cache")
	// Inside a Claude Code sandbox, such as a steward run on this repository,
	// the variable is already set; the read-only case below expects it unset.
	t.Setenv("CLAUDE_CODE_TMPDIR", "")
	os.Unsetenv("CLAUDE_CODE_TMPDIR")
	d := New(bin)
	d.probe = func() (bool, string) { return true, "stub" }
	dir := t.TempDir()

	transcript(t, initFull, resultOK)
	if _, err := d.Run(context.Background(), runner.Task{
		Role: runner.RoleSteward, Dir: dir, Schema: schema, Access: runner.SandboxedFull,
		Sandbox: runner.SandboxPolicy{WritePaths: []string{filepath.Join(dir, "repo")}},
	}, nil); err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(strings.TrimSpace(read(t, filepath.Join(out, "cache"))), "|")
	gocache, tmp, xdg := parts[0], parts[1], parts[2]
	cache := filepath.Dir(gocache)
	if tmp == "unset" || cache != filepath.Join(tmp, "cache") {
		t.Errorf("GOCACHE = %q, want it under %q/cache", gocache, tmp)
	}
	if xdg != "/home/u/.cache" {
		t.Errorf("XDG_CACHE_HOME = %q, must be left alone", xdg)
	}
	if !exists(filepath.Join(out, "cache-exists")) {
		t.Error("the cache directory did not exist while the agent ran")
	}
	if exists(tmp) {
		t.Errorf("%s was not removed after the run", tmp)
	}
	s := parseSettings(t, strings.Split(strings.TrimSpace(read(t, filepath.Join(out, "args"))), "\n"))
	if want := []string{filepath.Join(dir, "repo"), cache}; !slices.Equal(s.Sandbox.Filesystem.AllowWrite, want) {
		t.Errorf("allowWrite = %q, want %q", s.Sandbox.Filesystem.AllowWrite, want)
	}

	transcript(t, initRO, resultOK)
	if _, err := d.Run(context.Background(), runner.Task{Role: runner.RoleReviewer, Dir: dir, Schema: schema}, nil); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(read(t, filepath.Join(out, "cache"))); got != "/home/u/.cache/go-build|unset|/home/u/.cache" {
		t.Errorf("read-only agent: cache env = %q, want it untouched", got)
	}
}

// A TMPDIR that cannot be written into a sandbox rule is reported as such.
func TestRunRejectsUnusableTempDir(t *testing.T) {
	bin, out := fakeClaude(t)
	tmp := filepath.Join(t.TempDir(), "build(1)")
	if err := os.Mkdir(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", tmp)
	d := New(bin)
	d.probe = func() (bool, string) { return true, "stub" }
	_, err := d.Run(context.Background(), runner.Task{Dir: "/work/run", Schema: schema, Access: runner.SandboxedFull}, nil)
	if err == nil || !strings.Contains(err.Error(), "TMPDIR") {
		t.Fatalf("err = %v, want one that names TMPDIR", err)
	}
	if exists(filepath.Join(out, "args")) {
		t.Error("claude was started")
	}
	if left, _ := os.ReadDir(tmp); len(left) != 0 {
		t.Errorf("temp directory not cleaned up: %v", left)
	}
}

// The git-only profile is the read-only one plus a shell that is sandboxed
// with no network and no write paths, and that is not allowed to run whatever
// it likes: only the read-only git commands are.
func TestArgsSandboxedGit(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	d := New("claude")
	task := runner.Task{
		Dir: "/work/run", Schema: schema, Access: runner.SandboxedGit,
		Sandbox: runner.SandboxPolicy{DenyRead: []string{"/home/u/.ssh", "/state/mirrors"}, AllowRead: []string{"/state/mirrors/o@r.git"}, GitIn: "repo"},
	}
	argv, err := d.Args(task)
	if err != nil {
		t.Fatal(err)
	}
	s := parseSettings(t, argv)
	checkIsolation(t, argv, s)
	if got := flag(t, argv, "--tools"); got != "Bash,Read,Grep,Glob" {
		t.Errorf("--tools = %q", got)
	}
	sb := s.Sandbox
	if sb == nil || !sb.Enabled || !sb.FailIfUnavailable || sb.AllowUnsandboxedCommands == nil || *sb.AllowUnsandboxedCommands {
		t.Fatalf("sandbox must be on, required, with no unsandboxed escape: %+v", sb)
	}
	if sb.AutoAllowBashIfSandboxed {
		t.Error("a git-only shell must not run every sandboxed command")
	}
	if len(sb.Filesystem.AllowWrite) != 0 || len(sb.Network.AllowedDomains) != 0 || !sb.Network.StrictAllowlist {
		t.Errorf("no write paths and no network: %+v %+v", sb.Filesystem, sb.Network)
	}
	if !slices.Contains(sb.Filesystem.DenyRead, "/home/u/.ssh") || !slices.Contains(sb.Filesystem.DenyRead, "/state/mirrors") {
		t.Errorf("denyRead = %q", sb.Filesystem.DenyRead)
	}
	// Its own history is re-opened inside the hidden directory of mirrors.
	if !slices.Equal(sb.Filesystem.AllowRead, []string{"/state/mirrors/o@r.git"}) {
		t.Errorf("allowRead = %q", sb.Filesystem.AllowRead)
	}
	want := []string{"Bash(git -C repo log *)", "Bash(git -C repo diff *)", "Bash(git -C repo show *)", "Bash(git -C repo blame *)",
		"Bash(git -C repo merge-base *)", "Bash(git -C repo rev-parse *)", "Bash(git -C repo ls-files *)"}
	if !slices.Equal(s.Permissions.Allow, want) {
		t.Errorf("allow = %q, want %q", s.Permissions.Allow, want)
	}
	for _, tool := range []string{"Edit", "Write"} {
		if !slices.Contains(s.Permissions.Deny, tool) {
			t.Errorf("%s must be denied", tool)
		}
	}
	if slices.Contains(s.Permissions.Deny, "Bash") {
		t.Error("Bash must not be denied outright")
	}

	// It takes no write paths and no network hosts.
	for _, p := range []runner.SandboxPolicy{{WritePaths: []string{"/work/run/repo"}}, {NetworkAllow: []string{"example.org"}}, {GitIn: "repo", AllowRead: []string{"/state/mirrors/o!r.git"}}, {GitIn: ""}, {GitIn: "../x"}, {GitIn: "repo *"}} {
		if p.GitIn == "" && len(p.WritePaths)+len(p.NetworkAllow) > 0 {
			p.GitIn = "repo"
		}
		task.Sandbox = p
		if _, err := d.Args(task); err == nil {
			t.Errorf("accepted %+v", p)
		}
	}
}
