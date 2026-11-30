package gitlab

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kjulin/firehose/internal/forge"
)

type user struct {
	ID       int    `json:"id"`
	Username string `json:"username"`
}

type mergeRequest struct {
	Title           string   `json:"title"`
	Description     string   `json:"description"`
	State           string   `json:"state"`
	SHA             string   `json:"sha"`
	Draft           bool     `json:"draft"`
	WorkInProgress  bool     `json:"work_in_progress"`
	HasConflicts    bool     `json:"has_conflicts"`
	MergeStatus     string   `json:"merge_status"`
	SourceBranch    string   `json:"source_branch"`
	TargetBranch    string   `json:"target_branch"`
	SourceProjectID int      `json:"source_project_id"`
	TargetProjectID int      `json:"target_project_id"`
	WebURL          string   `json:"web_url"`
	Author          user     `json:"author"`
	Reviewers       []user   `json:"reviewers"`
	Labels          []string `json:"labels"`
	DiffRefs        *struct {
		BaseSHA  string `json:"base_sha"`
		StartSHA string `json:"start_sha"`
		HeadSHA  string `json:"head_sha"`
	} `json:"diff_refs"`
}

type discussion struct {
	ID    string `json:"id"`
	Notes []struct {
		ID         int       `json:"id"`
		Body       string    `json:"body"`
		Author     user      `json:"author"`
		CreatedAt  time.Time `json:"created_at"`
		System     bool      `json:"system"`
		Resolvable bool      `json:"resolvable"`
		Resolved   bool      `json:"resolved"`
		Position   *struct {
			NewPath string `json:"new_path"`
			OldPath string `json:"old_path"`
			NewLine int    `json:"new_line"`
			OldLine int    `json:"old_line"`
		} `json:"position"`
	} `json:"notes"`
}

// Self returns the username the token acts as. The answer is cached.
func (c *Client) Self(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.self == "" {
		var u user
		if _, err := c.do(ctx, http.MethodGet, "/user", nil, nil, &u); err != nil {
			return "", err
		}
		c.self = u.Username
	}
	return c.self, nil
}

func (c *Client) getMR(ctx context.Context, ref forge.ChangeRef) (mergeRequest, error) {
	var mr mergeRequest
	_, err := c.do(ctx, http.MethodGet, mrPath(ref), nil, nil, &mr)
	return mr, err
}

// ListOpen returns the open merge requests of the project.
func (c *Client) ListOpen(ctx context.Context, project string) ([]forge.ChangeRef, error) {
	mrs, err := list[struct {
		IID int `json:"iid"`
	}](ctx, c, projectPath(project)+"/merge_requests", url.Values{"state": {"opened"}})
	if err != nil {
		return nil, err
	}
	refs := make([]forge.ChangeRef, 0, len(mrs))
	for _, m := range mrs {
		refs = append(refs, forge.ChangeRef{Project: project, IID: m.IID})
	}
	return refs, nil
}

// GetChange fetches the merge request. For a merge request from a fork it
// also resolves the source project's path, which fails if the token cannot
// see the fork.
func (c *Client) GetChange(ctx context.Context, ref forge.ChangeRef) (forge.ChangeRequest, error) {
	mr, err := c.getMR(ctx, ref)
	if err != nil {
		return forge.ChangeRequest{}, err
	}
	cr := forge.ChangeRequest{
		Ref:           ref,
		URL:           mr.WebURL,
		Title:         mr.Title,
		Description:   mr.Description,
		Author:        mr.Author.Username,
		Labels:        mr.Labels,
		SourceBranch:  mr.SourceBranch,
		TargetBranch:  mr.TargetBranch,
		SourceProject: ref.Project,
		HeadSHA:       mr.SHA,
		Draft:         mr.Draft || mr.WorkInProgress,
		State:         forge.StateClosed, // closed, locked
		HasConflicts:  mr.HasConflicts,
	}
	switch mr.State {
	case "opened":
		cr.State = forge.StateOpen
	case "merged":
		cr.State = forge.StateMerged
	}
	// GitLab works out again whether the merge request can be merged, after
	// either branch has moved, and answers has_conflicts false until it has.
	// That is "not known", not "no conflicts".
	switch mr.MergeStatus {
	case "unchecked", "checking", "cannot_be_merged_recheck":
		cr.HasConflicts = false
		cr.ConflictsUnknown = mr.State == "opened"
	}
	for _, r := range mr.Reviewers {
		cr.Reviewers = append(cr.Reviewers, r.Username)
	}
	if mr.SourceProjectID != 0 && mr.SourceProjectID != mr.TargetProjectID {
		var p struct {
			Path string `json:"path_with_namespace"`
		}
		if _, err := c.do(ctx, http.MethodGet, "/projects/"+strconv.Itoa(mr.SourceProjectID), nil, nil, &p); err != nil {
			return forge.ChangeRequest{}, fmt.Errorf("gitlab: resolving source project: %w", err)
		}
		cr.SourceProject = p.Path
	}
	return cr, nil
}

// ListComments returns every note of every discussion, oldest first.
func (c *Client) ListComments(ctx context.Context, ref forge.ChangeRef) ([]forge.Comment, error) {
	discussions, err := list[discussion](ctx, c, mrPath(ref)+"/discussions", nil)
	if err != nil {
		return nil, err
	}
	var out []forge.Comment
	for _, d := range discussions {
		for _, n := range d.Notes {
			cm := forge.Comment{
				ID:         strconv.Itoa(n.ID),
				ThreadID:   d.ID,
				Author:     n.Author.Username,
				Body:       n.Body,
				CreatedAt:  n.CreatedAt,
				System:     n.System,
				Resolvable: n.Resolvable,
				Resolved:   n.Resolved,
			}
			if p := n.Position; p != nil {
				cm.Path, cm.Line = cmp.Or(p.NewPath, p.OldPath), cmp.Or(p.NewLine, p.OldLine)
			}
			out = append(out, cm)
		}
	}
	slices.SortStableFunc(out, func(a, b forge.Comment) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return out, nil
}

// UpsertComment updates the oldest note written by Self whose body contains
// key, or creates a new note. Notes by other authors are never touched.
func (c *Client) UpsertComment(ctx context.Context, ref forge.ChangeRef, key, body string) error {
	if key == "" {
		return errors.New("gitlab: upsert comment: empty key")
	}
	self, err := c.Self(ctx)
	if err != nil {
		return err
	}
	comments, err := c.ListComments(ctx, ref)
	if err != nil {
		return err
	}
	in := map[string]string{"body": body}
	for _, cm := range comments {
		if cm.Author == self && !cm.System && strings.Contains(cm.Body, key) {
			_, err := c.do(ctx, http.MethodPut, mrPath(ref)+"/notes/"+cm.ID, nil, in, nil)
			return err
		}
	}
	_, err = c.do(ctx, http.MethodPost, mrPath(ref)+"/notes", nil, in, nil)
	return err
}

// ResolveThread implements forge.Forge. threadID is the id of a discussion.
func (c *Client) ResolveThread(ctx context.Context, ref forge.ChangeRef, threadID string) error {
	_, err := c.do(ctx, http.MethodPut, mrPath(ref)+"/discussions/"+url.PathEscape(threadID), url.Values{"resolved": {"true"}}, nil, nil)
	return err
}

// PostFinding posts body as a diff discussion on the new side of f.File at
// f.Line. It refuses (wrapping forge.ErrSHAMismatch) when sha is no longer the
// head of the merge request's diff. When the finding has no position or
// GitLab rejects the position, body is posted as a discussion without a
// position, prefixed with the location: that is still a thread, which can be
// resolved.
func (c *Client) PostFinding(ctx context.Context, ref forge.ChangeRef, sha string, f forge.Finding, body string) error {
	mr, err := c.getMR(ctx, ref)
	if err != nil {
		return err
	}
	head := mr.SHA
	if mr.DiffRefs != nil {
		head = mr.DiffRefs.HeadSHA
	}
	if sha == "" || head != sha {
		return fmt.Errorf("gitlab: post finding: diff head is %q, want %q: %w", head, sha, forge.ErrSHAMismatch)
	}
	if mr.DiffRefs != nil && f.File != "" && f.Line > 0 {
		in := map[string]any{"body": body, "position": map[string]any{
			"position_type": "text",
			"base_sha":      mr.DiffRefs.BaseSHA,
			"start_sha":     mr.DiffRefs.StartSHA,
			"head_sha":      mr.DiffRefs.HeadSHA,
			"new_path":      f.File,
			"old_path":      f.File,
			"new_line":      f.Line,
		}}
		_, err := c.do(ctx, http.MethodPost, mrPath(ref)+"/discussions", nil, in, nil)
		var ae *APIError
		if err == nil || !errors.As(err, &ae) || (ae.Status != http.StatusBadRequest && ae.Status != http.StatusUnprocessableEntity) {
			return err
		}
	}
	switch {
	case f.File != "" && f.Line > 0:
		body = fmt.Sprintf("`%s:%d` — %s", f.File, f.Line, body)
	case f.File != "":
		body = fmt.Sprintf("`%s` — %s", f.File, body)
	}
	_, err = c.do(ctx, http.MethodPost, mrPath(ref)+"/discussions", nil, map[string]string{"body": body}, nil)
	return err
}

// Approve approves the merge request at sha. GitLab itself refuses when the
// head has moved, which is reported as forge.ErrSHAMismatch.
func (c *Client) Approve(ctx context.Context, ref forge.ChangeRef, sha string) error {
	return c.guarded(ctx, "approve", http.MethodPost, ref, sha)
}

// Merge merges the merge request at sha with the project's default merge
// settings. GitLab itself refuses when the head has moved, which is reported
// as forge.ErrSHAMismatch.
func (c *Client) Merge(ctx context.Context, ref forge.ChangeRef, sha string) error {
	return c.guarded(ctx, "merge", http.MethodPut, ref, sha)
}

// guarded runs a SHA-guarded write (approve or merge) and maps its errors.
func (c *Client) guarded(ctx context.Context, action, method string, ref forge.ChangeRef, sha string) error {
	if sha == "" {
		return fmt.Errorf("gitlab: %s: empty SHA", action) // GitLab would skip the head check
	}
	_, err := c.do(ctx, method, mrPath(ref)+"/"+action, nil, map[string]string{"sha": sha}, nil)
	var ae *APIError
	if !errors.As(err, &ae) {
		return err
	}
	switch ae.Status {
	case http.StatusConflict:
		return fmt.Errorf("gitlab: %s: %w (%s)", action, forge.ErrSHAMismatch, ae.Message)
	case http.StatusUnauthorized, http.StatusForbidden:
		return forge.Refused(fmt.Sprintf("gitlab: %s refused: %d %s (the token needs the api scope and a role that may %s this merge request, and may not be its author for approval)", action, ae.Status, ae.Message, action), ae)
	case http.StatusMethodNotAllowed, http.StatusNotAcceptable, http.StatusUnprocessableEntity:
		return forge.Refused(fmt.Sprintf("gitlab: %s rejected: %d %s (not mergeable, conflicts or blocked)", action, ae.Status, ae.Message), ae)
	}
	return err
}

// PermissionOf maps the user's effective access level on the project,
// inherited memberships included. Unknown users and non-members get PermNone.
func (c *Client) PermissionOf(ctx context.Context, project, username string) (forge.Permission, error) {
	var users []user
	if _, err := c.do(ctx, http.MethodGet, "/users", url.Values{"username": {username}}, nil, &users); err != nil {
		return forge.PermNone, err
	}
	if len(users) == 0 {
		return forge.PermNone, nil
	}
	var m struct {
		AccessLevel int `json:"access_level"`
	}
	_, err := c.do(ctx, http.MethodGet, projectPath(project)+"/members/all/"+strconv.Itoa(users[0].ID), nil, nil, &m)
	var ae *APIError
	if errors.As(err, &ae) && ae.Status == http.StatusNotFound {
		return forge.PermNone, nil
	}
	if err != nil {
		return forge.PermNone, err
	}
	switch {
	case m.AccessLevel >= 40:
		return forge.PermMaintain, nil
	case m.AccessLevel >= 30:
		return forge.PermWrite, nil
	case m.AccessLevel >= 10:
		return forge.PermRead, nil
	}
	return forge.PermNone, nil
}

// GitRemote returns the HTTPS clone URL of project and, when the client has a
// token, a basic-auth header line for git's http.extraHeader.
func (c *Client) GitRemote(_ context.Context, project string) (forge.GitRemote, error) {
	r := forge.GitRemote{URL: c.base + "/" + project + ".git"}
	if c.token != "" {
		r.AuthHeader = "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("oauth2:"+c.token))
	}
	return r, nil
}
