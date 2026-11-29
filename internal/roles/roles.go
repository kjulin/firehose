// Package roles holds what makes each agent role: its default prompt, the JSON
// Schema of its result, and the typed result. The prompts are the stable role
// instructions; the harness appends a short "Run context" section per call.
package roles

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/kjulin/firehose/internal/forge"
	"github.com/kjulin/firehose/internal/runner"
)

//go:embed prompts/*.md schemas/*.json
var files embed.FS

// ClassifierResult is the classifier's answer. Tier is the tier the agent
// believes is right; the harness only ever raises to it, never lowers.
type ClassifierResult struct {
	Tier    string   `json:"tier"`
	Reasons []string `json:"reasons"`
}

// ReviewResult is the reviewer's answer.
type ReviewResult struct {
	Summary  string          `json:"summary"`
	Findings []forge.Finding `json:"findings"` // new in this review, at most ten
	Resolved []string        `json:"resolved"` // threads of earlier findings that no longer hold
}

// StewardResult is the steward's answer. Move is fix or escalate.
type StewardResult struct {
	Move          string `json:"move"`
	Summary       string `json:"summary"`
	CommitMessage string `json:"commit_message"`
}

// ApproverResult is the approver's answer. Verdict is approve, reject or
// escalate; Fixable only matters for reject.
type ApproverResult struct {
	Verdict string   `json:"verdict"`
	Reasons []string `json:"reasons"`
	Fixable bool     `json:"fixable"`
}

func known(role runner.Role) bool {
	switch role {
	case runner.RoleClassifier, runner.RoleReviewer, runner.RoleSteward, runner.RoleApprover:
		return true
	}
	return false
}

// Prompt returns the embedded default prompt for role, or "" for an unknown role.
func Prompt(role runner.Role) string {
	if !known(role) {
		return ""
	}
	b, err := files.ReadFile("prompts/" + string(role) + ".md")
	if err != nil {
		panic(err) // embedded at build time
	}
	return string(b)
}

// Schema returns the JSON Schema of role's result, or nil for an unknown role.
// The classifier schema accepts any tier name; see ClassifierSchema.
func Schema(role runner.Role) json.RawMessage {
	if !known(role) {
		return nil
	}
	b, err := files.ReadFile("schemas/" + string(role) + ".json")
	if err != nil {
		panic(err) // embedded at build time
	}
	return b
}

// ClassifierSchema returns the classifier schema with tier restricted to the
// given tier names, which come from repo config.
func ClassifierSchema(tiers []string) json.RawMessage {
	var s map[string]any
	if err := json.Unmarshal(Schema(runner.RoleClassifier), &s); err != nil {
		panic(err)
	}
	s["properties"].(map[string]any)["tier"].(map[string]any)["enum"] = tiers
	b, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return b
}

var compiled sync.Map // runner.Role -> *jsonschema.Schema

func compile(role runner.Role) (*jsonschema.Schema, error) {
	if s, ok := compiled.Load(role); ok {
		return s.(*jsonschema.Schema), nil
	}
	raw := Schema(role)
	if raw == nil {
		return nil, fmt.Errorf("roles: unknown role %q", role)
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("roles: %s schema: %w", role, err)
	}
	c := jsonschema.NewCompiler()
	url := string(role) + ".json"
	if err := c.AddResource(url, doc); err != nil {
		return nil, fmt.Errorf("roles: %s schema: %w", role, err)
	}
	s, err := c.Compile(url)
	if err != nil {
		return nil, fmt.Errorf("roles: %s schema: %w", role, err)
	}
	compiled.Store(role, s)
	return s, nil
}

// Validate checks raw against the role's schema. It is the harness's own
// validation, independent of whatever the agent CLI enforced.
func Validate(role runner.Role, raw json.RawMessage) error {
	s, err := compile(role)
	if err != nil {
		return err
	}
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("roles: %s result is not valid JSON: %w", role, err)
	}
	if err := s.Validate(inst); err != nil {
		return fmt.Errorf("roles: %s result does not match its schema: %w", role, err)
	}
	return nil
}

// Decode validates raw against the role's schema and unmarshals it into T.
func Decode[T any](role runner.Role, raw json.RawMessage) (T, error) {
	var v T
	if err := Validate(role, raw); err != nil {
		return v, err
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return v, fmt.Errorf("roles: decoding %s result: %w", role, err)
	}
	return v, nil
}
