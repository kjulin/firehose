package core

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/kjulin/firehose/internal/forge"
	"github.com/kjulin/firehose/internal/secrets"
)

// scrubbingForge refuses to post anything that contains a secret. Comments
// are one of only two ways agent output leaves the machine (the other is a
// push, checked in fix).
type scrubbingForge struct {
	forge.Forge
	scr *secrets.Scrubber
}

func (s scrubbingForge) UpsertComment(ctx context.Context, ref forge.ChangeRef, key, body string) error {
	if err := s.scr.Check("comment", []byte(body)); err != nil {
		return err
	}
	return s.Forge.UpsertComment(ctx, ref, key, body)
}

func (s scrubbingForge) PostFinding(ctx context.Context, ref forge.ChangeRef, sha string, f forge.Finding, body string) error {
	if err := s.scr.Check("review finding", []byte(body)); err != nil {
		return err
	}
	return s.Forge.PostFinding(ctx, ref, sha, f, body)
}

func (s scrubbingForge) SetStatus(ctx context.Context, ref forge.ChangeRef, sha string, st forge.CommitStatus) error {
	if err := s.scr.Check("commit status", []byte(st.Description)); err != nil {
		return err
	}
	return s.Forge.SetStatus(ctx, ref, sha, st)
}

// readOnlyForge is the forge of a dry run: reads pass through, writes do
// nothing. Approve and Merge are errors, because a dry run must never reach
// them.
type readOnlyForge struct{ forge.Forge }

func (readOnlyForge) UpsertComment(context.Context, forge.ChangeRef, string, string) error {
	return nil
}

func (readOnlyForge) PostFinding(context.Context, forge.ChangeRef, string, forge.Finding, string) error {
	return nil
}

func (readOnlyForge) ResolveThread(context.Context, forge.ChangeRef, string) error {
	return nil
}

func (readOnlyForge) SetStatus(context.Context, forge.ChangeRef, string, forge.CommitStatus) error {
	return nil
}

func (readOnlyForge) Approve(context.Context, forge.ChangeRef, string) error {
	return fmt.Errorf("dry run: refusing to approve")
}

func (readOnlyForge) Merge(context.Context, forge.ChangeRef, string) error {
	return fmt.Errorf("dry run: refusing to merge")
}

// validate checks an agent result against the schema the task was given.
func validate(schema, raw json.RawMessage) error {
	if len(raw) == 0 {
		return fmt.Errorf("empty result")
	}
	var sdoc, inst any
	if err := json.Unmarshal(schema, &sdoc); err != nil {
		return fmt.Errorf("schema: %w", err)
	}
	if err := json.Unmarshal(raw, &inst); err != nil {
		return fmt.Errorf("not JSON: %w", err)
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource("result.json", sdoc); err != nil {
		return err
	}
	sch, err := c.Compile("result.json")
	if err != nil {
		return err
	}
	return sch.Validate(inst)
}
