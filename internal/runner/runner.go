// Package runner defines how firehose invokes a coding agent CLI. One driver
// exists per CLI (claude-code now, codex later).
package runner

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

type Role string

const (
	RoleClassifier Role = "classifier"
	RoleReviewer   Role = "reviewer"
	RoleSteward    Role = "steward"
	RoleApprover   Role = "approver"
)

// Access is what the agent may do. There are exactly two profiles; each driver
// maps them onto its own permission and sandbox flags.
type Access int

const (
	// ReadOnly: read/search files under Task.Dir. No shell, no edits, no web.
	ReadOnly Access = iota
	// SandboxedFull: all tools including a shell, confined by Task.Sandbox.
	// The driver must refuse to start if the sandbox is unavailable.
	SandboxedFull
	// SandboxedGit: ReadOnly plus a shell for looking at the history with
	// git. The shell runs in the sandbox with no network and nothing to write
	// to but Task.Dir; of Task.Sandbox only DenyRead, AllowRead and GitIn
	// apply. The driver allows read-only git commands on Sandbox.GitIn. That allowlist is a convenience, not the
	// boundary: the sandbox is.
	SandboxedGit
)

// ErrSandbox is what a driver's Run wraps when the sandbox that a task needs
// cannot be used on this machine.
var ErrSandbox = errors.New("sandbox unavailable")

// Sandboxed reports whether a runs commands in the sandbox.
func (a Access) Sandboxed() bool { return a == SandboxedFull || a == SandboxedGit }

// SandboxPolicy confines a SandboxedFull agent.
type SandboxPolicy struct {
	WritePaths   []string // absolute dirs the agent may write to
	DenyRead     []string // absolute paths the agent must not read
	AllowRead    []string // absolute paths inside a DenyRead path that it may read all the same
	GitIn        string   // SandboxedGit: the directory under Task.Dir whose history git may show, e.g. "repo"
	NetworkAllow []string // hostnames the shell may reach; nothing else
}

// Task is one agent invocation. Every call starts fresh; drivers must not
// depend on session resume.
type Task struct {
	Role    Role
	Prompt  string // full instructions for the role
	Dir     string // working directory (the run root)
	Access  Access
	Sandbox SandboxPolicy   // used when Access is SandboxedFull
	Schema  json.RawMessage // JSON Schema the final output must satisfy
	Model   string          // driver-specific, passed through; empty = driver default
	Effort  string          // driver-specific, passed through; empty = driver default
	Budget  float64         // USD cap for this call; 0 = none
	Timeout time.Duration   // 0 = none
	LogPath string          // where the driver writes the full transcript
}

// Activity is a live progress note from the agent, for the terminal.
type Activity struct {
	Kind string // "tool" (a tool call, shown by default) | "text" (agent prose, verbose only)
	Text string // one line, already summarised, e.g. "reading internal/x.go" or "$ go test ./..."
}

type Usage struct {
	InputTokens  int     `json:"input_tokens,omitempty"`
	OutputTokens int     `json:"output_tokens,omitempty"`
	CostUSD      float64 `json:"cost_usd,omitempty"`
}

type Result struct {
	Output json.RawMessage // the structured final output; the caller validates it again
	Usage  Usage
}

// Runner runs one task. It sends Activity on act while the agent works (act may
// be nil) and must not close it. A missing or unparsable final output is an error.
type Runner interface {
	Name() string
	Run(ctx context.Context, t Task, act chan<- Activity) (Result, error)
}
