// Package claudecode drives the Claude Code CLI (`claude -p`) as a
// runner.Runner.
//
// Every run is headless, starts fresh, and is configured only from the command
// line: the working directory is an untrusted checkout, so nothing in it (or in
// the user's own Claude Code setup) may configure the agent. The flags were
// established against Claude Code 2.1.332; see Args.
package claudecode

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/kjulin/firehose/internal/runner"
)

// Errors returned by Run, wrapped with detail. Test with errors.Is.
var (
	ErrNotFound  = errors.New("claude-code: binary not found")
	ErrSandbox   = fmt.Errorf("claude-code: %w", runner.ErrSandbox)
	ErrIsolation = errors.New("claude-code: session did not start with the requested restrictions")
	ErrExit      = errors.New("claude-code: process failed")
	ErrAgent     = errors.New("claude-code: run ended in an error")
	ErrBudget    = errors.New("claude-code: budget exceeded")
	ErrNoOutput  = errors.New("claude-code: no structured output")
	ErrTimeout   = errors.New("claude-code: timed out")
)

// Config-isolation modes, as reported by Check.
const (
	ModeRestricted = "restricted" // --safe-mode --restricted; works with any login
	ModeBare       = "bare"       // --bare --restricted; needs ANTHROPIC_API_KEY or a cloud provider
)

// Driver runs tasks with the Claude Code CLI.
type Driver struct {
	Bin       string   // path or name of the claude binary
	StripEnv  []string // env var NAMES removed from the child's environment (forge token vars)
	StripVals []string // env vars whose VALUE equals any of these are removed too

	// ForceBare selects the config-isolation mode. True uses --bare, which
	// never reads a subscription login and, in 2.1.332, leaves a read-only
	// agent with the Read tool alone (no Grep or Glob). Nil or false uses
	// --safe-mode, which works with every kind of login and is the mode
	// verified against hostile project config.
	ForceBare *bool

	// AllowUnixSockets sets sandbox.network.allowAllUnixSockets for
	// SandboxedFull runs. It makes Claude Code skip its seccomp helper, which
	// cannot start where nested user namespaces are restricted (Ubuntu's
	// AppArmor bwrap profile). The cost: sandboxed commands can connect to unix
	// sockets on the host. The driver hides the well-known container-runtime
	// and ssh-agent sockets; list any others in SandboxPolicy.DenyRead.
	AllowUnixSockets bool

	probe func() (ok bool, detail string) // replaces the sandbox probe in tests
}

// New returns a Driver for the given claude binary.
func New(bin string) *Driver { return &Driver{Bin: bin} }

var _ runner.Runner = (*Driver)(nil)

// Name implements runner.Runner.
func (d *Driver) Name() string { return "claude-code" }

func (d *Driver) mode() string {
	if d.ForceBare != nil && *d.ForceBare {
		return ModeBare
	}
	return ModeRestricted
}

var (
	readOnlyTools = []string{"Read", "Grep", "Glob"}
	gitTools      = []string{"Bash", "Read", "Grep", "Glob"}
	fullTools     = []string{"Bash", "Read", "Edit", "Write", "Grep", "Glob"}

	// What a SandboxedGit shell may run without being asked, which in a
	// headless run means: at all. The agent runs them as
	// "git -C <SandboxPolicy.GitIn> <subcommand> ...": Claude Code refuses
	// "cd <dir> && git ..." whatever the rules say, and each rule is matched
	// as written, so no other option before the subcommand (git -c) passes.
	// Claude Code also runs its built-in set of read-only commands (ls, cat,
	// grep and the like) whatever is listed here.
	gitReadOnly = []string{"log", "diff", "show", "blame", "merge-base", "rev-parse", "ls-files"}
	efforts     = []string{"low", "medium", "high", "xhigh", "max"}

	// Never visible to sandboxed shell commands, whatever the caller strips.
	credentialEnv = []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN"}

	// Hidden from the sandbox when AllowUnixSockets is set (if they exist).
	hostSockets = []string{
		"/run/docker.sock", "/var/run/docker.sock",
		"/run/containerd/containerd.sock", "/run/podman/podman.sock",
		"/run/crio/crio.sock", "/tmp/cc-socks",
	}
)

// gitInOK is what SandboxPolicy.GitIn may be: one plain path element, which
// goes into a permission rule as it is.
var gitInOK = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)

func tools(a runner.Access) []string {
	switch a {
	case runner.SandboxedFull:
		return fullTools
	case runner.SandboxedGit:
		return gitTools
	}
	return readOnlyTools
}

// Args builds the full argv (argv[0] is Bin) for a task without running it.
// The prompt is not part of it; Run passes it on stdin.
//
// Both profiles:
//
//   - -p --output-format stream-json --verbose --json-schema: headless run,
//     streamed events, schema-validated result in the final result event.
//   - --setting-sources "" --strict-mcp-config --restricted, plus --safe-mode
//     or --bare, plus disableAllHooks: no user, project or local settings, no
//     hooks, no MCP servers, no CLAUDE.md, skills, plugins or custom agents.
//   - --tools: the only built-in tools that exist for the agent.
//   - --permission-mode dontAsk --permission-prompts none: anything not
//     explicitly allowed is denied without waiting for anyone.
//
// ReadOnly gets Read, Grep and Glob, which --restricted confines to Dir.
// SandboxedFull adds Bash, Edit and Write: Bash runs only inside the built-in
// sandbox built from Task.Sandbox, Edit and Write only under WritePaths. Dir
// itself and a private temp dir are always writable by sandboxed commands.
// SandboxedGit adds Bash alone, in the same sandbox with no network and no
// write paths, and only the read-only git commands are allowed in it.
func (d *Driver) Args(t runner.Task) ([]string, error) { return d.args(t, nil) }

// args is Args with scratch: extra directories sandboxed commands may write
// to. They get no edit rule and are not added as working directories, so
// the settings grant the file tools nothing there; that the tools are in fact
// refused is not tested against the real CLI.
func (d *Driver) args(t runner.Task, scratch []string) ([]string, error) {
	if t.Access != runner.ReadOnly && !t.Access.Sandboxed() {
		return nil, fmt.Errorf("claude-code: unknown access profile %d", t.Access)
	}
	if t.Access == runner.SandboxedGit && len(t.Sandbox.WritePaths)+len(t.Sandbox.NetworkAllow) > 0 {
		return nil, errors.New("claude-code: a git-only shell takes no write paths and no network hosts")
	}
	if in := t.Sandbox.GitIn; t.Access == runner.SandboxedGit && !gitInOK.MatchString(in) {
		return nil, fmt.Errorf("claude-code: a git-only shell needs a plain directory name for git, not %q", in)
	}
	if !filepath.IsAbs(t.Dir) {
		return nil, fmt.Errorf("claude-code: task dir %q must be absolute", t.Dir)
	}
	if !json.Valid(t.Schema) {
		return nil, errors.New("claude-code: task schema is missing or not valid JSON")
	}
	if t.Effort != "" && !slices.Contains(efforts, t.Effort) {
		// The CLI only warns about an unknown effort and carries on with its default.
		return nil, fmt.Errorf("claude-code: effort %q is not one of %s", t.Effort, strings.Join(efforts, ", "))
	}
	if t.Budget < 0 {
		return nil, fmt.Errorf("claude-code: negative budget %v", t.Budget)
	}
	settings, addDirs, err := d.settings(t, scratch)
	if err != nil {
		return nil, err
	}

	isolation := "--safe-mode"
	if d.mode() == ModeBare {
		isolation = "--bare"
	}
	argv := []string{
		d.Bin, "-p",
		"--output-format", "stream-json", "--verbose",
		"--json-schema", string(t.Schema),
		"--no-session-persistence",
		"--disable-slash-commands",
		"--setting-sources", "",
		"--strict-mcp-config",
		"--restricted", isolation,
		"--permission-mode", "dontAsk",
		"--permission-prompts", "none",
		"--tools", strings.Join(tools(t.Access), ","),
		"--disallowedTools", "mcp__*",
		"--settings", settings,
	}
	for _, dir := range addDirs {
		argv = append(argv, "--add-dir", dir)
	}
	if t.Model != "" {
		argv = append(argv, "--model", t.Model)
	}
	if t.Effort != "" {
		argv = append(argv, "--effort", t.Effort)
	}
	if t.Budget > 0 {
		argv = append(argv, "--max-budget-usd", strconv.FormatFloat(t.Budget, 'f', -1, 64))
	}
	return argv, nil
}

// settings returns the --settings JSON for a task and the write paths outside
// t.Dir, which have to be added as working directories for the file tools.
func (d *Driver) settings(t runner.Task, scratch []string) (string, []string, error) {
	p := t.Sandbox
	for _, path := range slices.Concat(p.WritePaths, p.DenyRead, p.AllowRead, scratch) {
		if err := checkPath(path); err != nil {
			return "", nil, err
		}
	}
	denyRead := slices.Clone(p.DenyRead)
	hide := func(path string) { // driver-chosen paths: only those that exist and fit a rule
		if _, err := os.Stat(path); path != "" && err == nil && checkPath(path) == nil {
			denyRead = append(denyRead, path)
		}
	}
	hide(credentialsFile())

	deny := []string{"WebFetch", "WebSearch", "Agent", "Task", "NotebookEdit"}
	switch t.Access {
	case runner.ReadOnly:
		deny = append(deny, "Bash", "Edit", "Write")
	case runner.SandboxedGit:
		deny = append(deny, "Edit", "Write")
	}
	perms := map[string]any{
		"defaultMode":                  "dontAsk",
		"disableBypassPermissionsMode": "disable",
	}
	s := map[string]any{"disableAllHooks": true, "permissions": perms}

	var addDirs []string
	if t.Access.Sandboxed() {
		for _, h := range p.NetworkAllow {
			if strings.TrimSpace(h) == "" {
				return "", nil, errors.New("claude-code: empty host in network allowlist")
			}
		}
		var allow []string
		for _, w := range p.WritePaths {
			allow = append(allow, "Edit("+rulePath(w)+"/**)")
			if w != t.Dir && !strings.HasPrefix(w, t.Dir+"/") {
				addDirs = append(addDirs, w)
			}
		}
		if t.Access == runner.SandboxedGit {
			for _, sub := range gitReadOnly {
				allow = append(allow, "Bash(git -C "+p.GitIn+" "+sub+" *)")
			}
		}
		perms["allow"] = orEmpty(allow)

		network := map[string]any{
			"allowedDomains":  orEmpty(p.NetworkAllow),
			"strictAllowlist": true,
		}
		if d.AllowUnixSockets {
			network["allowAllUnixSockets"] = true
			for _, sock := range hostSockets {
				hide(sock)
			}
			hide(os.Getenv("SSH_AUTH_SOCK"))
		}
		var envDeny []map[string]string
		for _, name := range slices.Concat(credentialEnv, d.StripEnv) {
			envDeny = append(envDeny, map[string]string{"name": name, "mode": "deny"})
		}
		s["sandbox"] = map[string]any{
			"enabled":                  true,
			"failIfUnavailable":        true,
			"allowUnsandboxedCommands": false,
			// A full shell runs whatever it likes inside the sandbox. A
			// git-only shell is held to the allow rules above.
			"autoAllowBashIfSandboxed": t.Access == runner.SandboxedFull,
			"excludedCommands":         []string{},
			"filesystem": map[string]any{
				"allowWrite": orEmpty(slices.Concat(p.WritePaths, scratch)),
				"denyRead":   orEmpty(denyRead),
				// The narrower path wins: this re-opens a path inside one
				// that denyRead hides.
				"allowRead": orEmpty(p.AllowRead),
			},
			"network":     network,
			"credentials": map[string]any{"envVars": envDeny},
		}
	}
	// A Read deny rule also blocks Grep, Glob, Edit and Write on the path.
	for _, path := range denyRead {
		deny = append(deny, "Read("+rulePath(path)+")", "Read("+rulePath(path)+"/**)")
	}
	perms["deny"] = deny

	b, err := json.Marshal(s)
	if err != nil {
		return "", nil, err
	}
	return string(b), addDirs, nil
}

// checkPath rejects paths that cannot be written safely into a permission
// rule: rules are gitignore-style patterns inside parentheses.
func checkPath(p string) error {
	if !filepath.IsAbs(p) || filepath.Clean(p) != p || p == "/" {
		return fmt.Errorf("claude-code: sandbox path %q must be absolute and clean", p)
	}
	if strings.ContainsAny(p, "*?[]{}()!\n") {
		return fmt.Errorf("claude-code: sandbox path %q contains pattern characters", p)
	}
	return nil
}

// rulePath writes an absolute path the way Read and Edit rules want it: "//"
// anchors at the filesystem root, a single "/" would mean the settings source.
func rulePath(abs string) string { return "/" + abs }

func orEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// credentialsFile is where Claude Code keeps a subscription login. Sandboxed
// commands can otherwise read it like any other file.
func credentialsFile() string {
	dir := os.Getenv("CLAUDE_CONFIG_DIR")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		dir = filepath.Join(home, ".claude")
	}
	return filepath.Join(dir, ".credentials.json")
}
