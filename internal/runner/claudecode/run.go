package claudecode

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/kjulin/firehose/internal/runner"
)

var (
	// killGrace is how long the process group gets between SIGTERM and SIGKILL.
	killGrace = 3 * time.Second
	// resultGrace is how long the process may linger after its result event,
	// for instance waiting on something the agent left running.
	resultGrace = 15 * time.Second
)

// sessionEnv are variables a surrounding Claude Code session sets for its
// children. Inherited, they would tie the agent to that session.
var sessionEnv = []string{
	"CLAUDECODE", "CLAUDE_PID", "CLAUDE_EFFORT",
	"CLAUDE_CODE_CHILD_SESSION", "CLAUDE_CODE_CHILD_NOTES_DIR", "CLAUDE_CODE_ENTRYPOINT",
	"CLAUDE_CODE_EXECPATH", "CLAUDE_CODE_SESSION_ID", "CLAUDE_CODE_SESSION_ATTENDED",
	"CLAUDE_CODE_MESSAGING_SOCKET", "CLAUDE_CODE_MESSAGING_TOKEN",
}

// env is the child's environment: ours, minus StripEnv names, StripVals values
// and the variables of a surrounding Claude Code session.
func (d *Driver) env() []string {
	var out []string
	for _, kv := range os.Environ() {
		name, val, _ := strings.Cut(kv, "=")
		if slices.Contains(d.StripEnv, name) || slices.Contains(sessionEnv, name) {
			continue
		}
		if val != "" && slices.Contains(d.StripVals, val) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// cacheEnv points the build-result caches of common tools at dir. The cache
// lives for one agent run only: a cache shared between runs would let one
// merge request plant build results that a later run trusts.
//
// Only caches of derived results are moved. Download caches (Go's module
// cache, npm, pip, everything else under ~/.cache) stay where they are,
// readable but not writable, so what is already on the machine remains
// usable; XDG_CACHE_HOME is therefore left alone. None of these variables
// means anything to the claude process itself, which also receives them.
func cacheEnv(dir string) []string {
	return []string{
		"GOCACHE=" + filepath.Join(dir, "go-build"),
		"GOLANGCI_LINT_CACHE=" + filepath.Join(dir, "golangci-lint"),
		"RUFF_CACHE_DIR=" + filepath.Join(dir, "ruff"),
		"MYPY_CACHE_DIR=" + filepath.Join(dir, "mypy"),
	}
}

// Run implements runner.Runner. On an error that came with a result event
// (budget, agent error, no structured output) the returned Result still
// carries the usage.
func (d *Driver) Run(ctx context.Context, t runner.Task, act chan<- runner.Activity) (runner.Result, error) {
	bin, err := exec.LookPath(d.Bin)
	if err != nil {
		return runner.Result{}, fmt.Errorf("%w: %q: %v", ErrNotFound, d.Bin, err)
	}
	env := d.env()
	var scratch []string
	if t.Access == runner.SandboxedFull {
		if ok, detail := d.sandboxProbe(); !ok {
			return runner.Result{}, fmt.Errorf("%w: %s", ErrSandbox, detail)
		}
		// Sandboxed commands may always write to Claude Code's temp dir. The
		// default one is shared by every Claude Code session of this user.
		tmp, err := os.MkdirTemp("", "firehose-claude-")
		if err != nil {
			return runner.Result{}, fmt.Errorf("claude-code: %w", err)
		}
		defer os.RemoveAll(tmp)
		// The cache below becomes a sandbox rule, which cannot hold every path.
		if err := checkPath(tmp); err != nil {
			return runner.Result{}, fmt.Errorf("claude-code: the temp directory cannot be used for the sandbox, set TMPDIR to a plain path: %w", err)
		}
		env = append(env, "CLAUDE_CODE_TMPDIR="+tmp)

		// Build tools keep their result caches under the home directory,
		// which is read-only in the sandbox, so a Go build could not run.
		cache := filepath.Join(tmp, "cache")
		if err := os.Mkdir(cache, 0o700); err != nil {
			return runner.Result{}, fmt.Errorf("claude-code: %w", err)
		}
		scratch = append(scratch, cache)
		env = append(env, cacheEnv(cache)...)
	}
	argv, err := d.args(t, scratch)
	if err != nil {
		return runner.Result{}, err
	}

	var logw io.Writer = io.Discard
	if t.LogPath != "" {
		f, err := os.OpenFile(t.LogPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return runner.Result{}, fmt.Errorf("claude-code: transcript: %w", err)
		}
		defer f.Close()
		logw = f
	}

	parent := ctx
	if t.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, t.Timeout)
		defer cancel()
	}

	cmd := exec.Command(bin, argv[1:]...)
	cmd.Dir = t.Dir
	cmd.Env = env
	cmd.Stdin = strings.NewReader(t.Prompt)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = killGrace
	stderr := &tail{max: 4 << 10}
	cmd.Stderr = stderr
	if t.LogPath != "" {
		// Next to the transcript: the exact command line (it holds no
		// secrets; the prompt goes over stdin) and everything on stderr.
		stem := strings.TrimSuffix(t.LogPath, ".jsonl")
		os.WriteFile(stem+".cmd", []byte(strings.Join(argv, "\n")+"\n"), 0o600)
		if f, err := os.OpenFile(stem+".stderr", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600); err == nil {
			defer f.Close()
			cmd.Stderr = io.MultiWriter(stderr, f)
		}
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return runner.Result{}, fmt.Errorf("claude-code: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return runner.Result{}, fmt.Errorf("%w: starting %s: %v", ErrExit, bin, err)
	}

	// The child leads its own process group. Kill the whole group when the
	// context ends or the stream shows a session we must not let continue.
	pgid, grace := cmd.Process.Pid, killGrace
	abort, exited := make(chan struct{}), make(chan struct{})
	var once sync.Once
	kill := func() { once.Do(func() { close(abort) }) }
	go func() {
		select {
		case <-ctx.Done():
		case <-abort:
		case <-exited:
			return
		}
		_ = syscall.Kill(-pgid, syscall.SIGTERM)
		select {
		case <-exited:
		case <-time.After(grace):
		}
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	}()

	s := &stream{task: t, act: act}
	br := bufio.NewReaderSize(stdout, 64<<10)
	for {
		line, rerr := br.ReadBytes('\n') // events can be megabytes long
		if len(line) > 0 {
			_, _ = logw.Write(line)
			hadResult := s.result != nil
			s.handle(line)
			switch {
			case s.violation != "":
				kill()
			case s.result != nil && !hadResult:
				defer time.AfterFunc(resultGrace, kill).Stop()
			}
		}
		if rerr != nil {
			break
		}
	}
	waitErr := cmd.Wait()
	close(exited)
	_ = syscall.Kill(-pgid, syscall.SIGKILL) // whatever the agent left running

	res := runner.Result{}
	switch r := s.result; {
	case s.violation != "":
		return res, fmt.Errorf("%w: %s", ErrIsolation, s.violation)
	case r != nil:
		res.Usage = r.usage()
		switch {
		case r.Subtype == "error_max_budget_usd":
			return res, fmt.Errorf("%w: %s (spent $%.4f of $%v)", ErrBudget, r.detail(), r.Cost, t.Budget)
		case r.IsError || r.Subtype != "success":
			return res, fmt.Errorf("%w: subtype=%s terminal_reason=%s: %s", ErrAgent, r.Subtype, r.TerminalReason, r.detail())
		case len(r.Structured) == 0 || string(r.Structured) == "null":
			why := "the agent finished without one"
			if r.StopReason == "refusal" {
				why = "the model refused"
			}
			return res, fmt.Errorf("%w: %s (stop_reason=%s); final text: %q", ErrNoOutput, why, r.StopReason, truncate(r.text(), 300))
		}
		res.Output = r.Structured
		return res, nil
	case parent.Err() != nil:
		return res, fmt.Errorf("claude-code: %w", parent.Err())
	case ctx.Err() != nil:
		return res, fmt.Errorf("%w after %s; process group killed", ErrTimeout, t.Timeout)
	case waitErr != nil:
		return res, fmt.Errorf("%w: %v; stderr: %s", ErrExit, waitErr, stderr.lastLines(10))
	}
	return res, fmt.Errorf("%w: the stream ended without a result event; stderr: %s", ErrNoOutput, stderr.lastLines(10))
}

// event is one line of `--output-format stream-json`. Only the fields the
// driver uses are decoded; which ones are set depends on Type and Subtype.
type event struct {
	Type    string `json:"type"`    // system | assistant | user | result | ...
	Subtype string `json:"subtype"` // system: init, ...; result: success, error_max_budget_usd, ...

	// system/init
	Tools          []string          `json:"tools"`
	MCPServers     []json.RawMessage `json:"mcp_servers"`
	PermissionMode string            `json:"permissionMode"`
	SandboxEnabled bool              `json:"sandbox_enabled"`

	// assistant
	Message json.RawMessage `json:"message"`

	// result
	IsError        bool            `json:"is_error"`
	Result         json.RawMessage `json:"result"`            // final text, or null
	Structured     json.RawMessage `json:"structured_output"` // absent when there is none
	Errors         []string        `json:"errors"`
	StopReason     string          `json:"stop_reason"`
	TerminalReason string          `json:"terminal_reason"`
	Cost           float64         `json:"total_cost_usd"`
	Usage          struct {
		Input         int `json:"input_tokens"`
		Output        int `json:"output_tokens"`
		CacheCreation int `json:"cache_creation_input_tokens"`
		CacheRead     int `json:"cache_read_input_tokens"`
	} `json:"usage"`
}

func (e *event) usage() runner.Usage {
	return runner.Usage{
		InputTokens:  e.Usage.Input + e.Usage.CacheCreation + e.Usage.CacheRead,
		OutputTokens: e.Usage.Output,
		CostUSD:      e.Cost,
	}
}

func (e *event) text() string {
	var s string
	_ = json.Unmarshal(e.Result, &s)
	return s
}

func (e *event) detail() string {
	if len(e.Errors) > 0 {
		return strings.Join(e.Errors, "; ")
	}
	if s := e.text(); s != "" {
		return truncate(s, 500)
	}
	return "no detail given"
}

// stream consumes events: it forwards activity, keeps the last result event
// and checks that the session started with the restrictions that were asked for.
type stream struct {
	task      runner.Task
	act       chan<- runner.Activity
	result    *event
	violation string
}

func (s *stream) handle(line []byte) {
	var e event
	if json.Unmarshal(line, &e) != nil {
		return
	}
	switch {
	case e.Type == "system" && e.Subtype == "init":
		s.violation = s.checkInit(&e)
	case e.Type == "assistant":
		var m struct {
			Content []struct {
				Type  string         `json:"type"`
				Text  string         `json:"text"`
				Name  string         `json:"name"`
				Input map[string]any `json:"input"`
			} `json:"content"`
		}
		if json.Unmarshal(e.Message, &m) != nil {
			return
		}
		for _, c := range m.Content {
			switch {
			case c.Type == "tool_use" && c.Name != "StructuredOutput":
				s.emit("tool", s.toolLine(c.Name, c.Input))
			case c.Type == "text" && strings.TrimSpace(c.Text) != "":
				first, _, _ := strings.Cut(strings.TrimSpace(c.Text), "\n")
				s.emit("text", truncate(first, 200))
			}
		}
	case e.Type == "result":
		s.result = &e // a later turn may emit another; the last one counts
	}
}

// checkInit compares what the session reports about itself with what the
// flags asked for. Settings that fail validation are ignored silently in
// print mode, so this is the only proof that the restrictions took hold.
func (s *stream) checkInit(e *event) string {
	allowed := append([]string{"StructuredOutput"}, tools(s.task.Access)...)
	for _, name := range e.Tools {
		if !slices.Contains(allowed, name) {
			return fmt.Sprintf("tool %q is available to the agent", name)
		}
	}
	switch {
	case len(e.MCPServers) > 0:
		return fmt.Sprintf("%d MCP server(s) loaded", len(e.MCPServers))
	case e.PermissionMode != "dontAsk":
		return fmt.Sprintf("permission mode is %q, not dontAsk", e.PermissionMode)
	case s.task.Access == runner.SandboxedFull && !e.SandboxEnabled:
		return "the sandbox is not enabled"
	}
	return ""
}

// emit never blocks: a full or nil channel drops the note.
func (s *stream) emit(kind, text string) {
	select {
	case s.act <- runner.Activity{Kind: kind, Text: text}:
	default:
	}
}

func (s *stream) toolLine(name string, in map[string]any) string {
	str := func(key string) string { v, _ := in[key].(string); return v }
	path := func() string { return strings.TrimPrefix(str("file_path"), s.task.Dir+"/") }
	switch name {
	case "Read":
		return "reading " + path()
	case "Edit":
		return "editing " + path()
	case "Write":
		return "writing " + path()
	case "Grep", "Glob":
		return fmt.Sprintf("searching %q", str("pattern"))
	case "Bash":
		return "$ " + truncate(strings.Join(strings.Fields(str("command")), " "), 120)
	}
	return name
}

// truncate cuts s to at most n runes, marking the cut.
func truncate(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}

// tail is an io.Writer that keeps the last max bytes written to it.
type tail struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = t.buf[len(t.buf)-t.max:]
	}
	return len(p), nil
}

func (t *tail) lastLines(n int) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	lines := bytes.Split(bytes.TrimSpace(t.buf), []byte("\n"))
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	if out := string(bytes.Join(lines, []byte(" | "))); out != "" {
		return out
	}
	return "(empty)"
}
