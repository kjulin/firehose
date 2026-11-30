package github

import (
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
	Login string `json:"login"`
}

type pullRequest struct {
	Title     string `json:"title"`
	Body      string `json:"body"`
	State     string `json:"state"`
	Merged    bool   `json:"merged"`
	Draft     bool   `json:"draft"`
	Mergeable *bool  `json:"mergeable"` // null while GitHub is still computing it
	HTMLURL   string `json:"html_url"`
	User      user   `json:"user"`
	Labels    []struct {
		Name string `json:"name"`
	} `json:"labels"`
	RequestedReviewers []user `json:"requested_reviewers"`
	Head               struct {
		Ref  string `json:"ref"`
		SHA  string `json:"sha"`
		Repo *struct {
			FullName string `json:"full_name"`
		} `json:"repo"` // null when the fork was deleted
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

// Self returns the login the token acts as. The answer is cached.
func (c *Client) Self(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.self == "" {
		var u user
		if _, err := c.do(ctx, http.MethodGet, "/user", nil, nil, &u); err != nil {
			return "", err
		}
		c.self = u.Login
	}
	return c.self, nil
}

func (c *Client) getPR(ctx context.Context, ref forge.ChangeRef) (pullRequest, error) {
	var pr pullRequest
	_, err := c.do(ctx, http.MethodGet, prPath(ref), nil, nil, &pr)
	return pr, err
}

// ListOpen returns the open pull requests of the repository.
func (c *Client) ListOpen(ctx context.Context, project string) ([]forge.ChangeRef, error) {
	prs, err := list[struct {
		Number int `json:"number"`
	}](ctx, c, repoPath(project)+"/pulls", url.Values{"state": {"open"}})
	if err != nil {
		return nil, err
	}
	refs := make([]forge.ChangeRef, 0, len(prs))
	for _, p := range prs {
		refs = append(refs, forge.ChangeRef{Project: project, IID: p.Number})
	}
	return refs, nil
}

// GetChange fetches the pull request.
func (c *Client) GetChange(ctx context.Context, ref forge.ChangeRef) (forge.ChangeRequest, error) {
	pr, err := c.getPR(ctx, ref)
	if err != nil {
		return forge.ChangeRequest{}, err
	}
	cr := forge.ChangeRequest{
		Ref:           ref,
		URL:           pr.HTMLURL,
		Title:         pr.Title,
		Description:   pr.Body,
		Author:        pr.User.Login,
		SourceBranch:  pr.Head.Ref,
		TargetBranch:  pr.Base.Ref,
		SourceProject: "(deleted fork)",
		HeadSHA:       pr.Head.SHA,
		Draft:         pr.Draft,
		State:         forge.StateClosed,
		HasConflicts:  pr.Mergeable != nil && !*pr.Mergeable,
	}
	// GitHub answers null while it computes this again, which it starts when
	// either branch moves. Only an open pull request has an answer pending.
	cr.ConflictsUnknown = pr.Mergeable == nil && pr.State == "open"
	switch {
	case pr.Merged:
		cr.State = forge.StateMerged
	case pr.State == "open":
		cr.State = forge.StateOpen
	}
	if pr.Head.Repo != nil {
		cr.SourceProject = pr.Head.Repo.FullName
		if strings.EqualFold(cr.SourceProject, ref.Project) {
			cr.SourceProject = ref.Project
		}
	}
	for _, l := range pr.Labels {
		cr.Labels = append(cr.Labels, l.Name)
	}
	for _, r := range pr.RequestedReviewers {
		cr.Reviewers = append(cr.Reviewers, r.Login)
	}
	return cr, nil
}

type issueComment struct {
	ID        int64     `json:"id"`
	Body      string    `json:"body"`
	User      user      `json:"user"`
	CreatedAt time.Time `json:"created_at"`
}

func (c *Client) issueComments(ctx context.Context, ref forge.ChangeRef) ([]issueComment, error) {
	return list[issueComment](ctx, c, issuePath(ref)+"/comments", nil)
}

const threadsQuery = `query($owner:String!,$name:String!,$number:Int!,$after:String){
  repository(owner:$owner,name:$name){pullRequest(number:$number){
    reviewThreads(first:100,after:$after){
      pageInfo{hasNextPage endCursor}
      nodes{id isResolved comments(first:100){nodes{
        databaseId body createdAt path line originalLine author{login __typename}
      }}}
    }
  }}
}`

type reviewThread struct {
	ID         string `json:"id"`
	IsResolved bool   `json:"isResolved"`
	Comments   struct {
		Nodes []struct {
			DatabaseID   int64     `json:"databaseId"`
			Body         string    `json:"body"`
			CreatedAt    time.Time `json:"createdAt"`
			Path         string    `json:"path"`
			Line         int       `json:"line"`
			OriginalLine int       `json:"originalLine"`
			Author       *struct {
				Login    string `json:"login"`
				Typename string `json:"__typename"`
			} `json:"author"` // null for deleted accounts
		} `json:"nodes"`
	} `json:"comments"`
}

func (c *Client) reviewThreads(ctx context.Context, ref forge.ChangeRef) ([]reviewThread, error) {
	owner, name, ok := strings.Cut(ref.Project, "/")
	if !ok {
		return nil, fmt.Errorf("github: bad repository %q", ref.Project)
	}
	var all []reviewThread
	var after any
	for {
		var out struct {
			Repository struct {
				PullRequest *struct {
					ReviewThreads struct {
						PageInfo struct {
							HasNextPage bool   `json:"hasNextPage"`
							EndCursor   string `json:"endCursor"`
						} `json:"pageInfo"`
						Nodes []reviewThread `json:"nodes"`
					} `json:"reviewThreads"`
				} `json:"pullRequest"`
			} `json:"repository"`
		}
		vars := map[string]any{"owner": owner, "name": name, "number": ref.IID, "after": after}
		if err := c.gql(ctx, threadsQuery, vars, &out); err != nil {
			return nil, err
		}
		pr := out.Repository.PullRequest
		if pr == nil {
			return nil, fmt.Errorf("github: pull request %s#%d not found", ref.Project, ref.IID)
		}
		all = append(all, pr.ReviewThreads.Nodes...)
		if !pr.ReviewThreads.PageInfo.HasNextPage {
			return all, nil
		}
		after = pr.ReviewThreads.PageInfo.EndCursor
	}
}

// ListComments returns, oldest first: the conversation comments, the comments
// of every review thread, and the summary text of submitted reviews. Only
// review threads are resolvable.
func (c *Client) ListComments(ctx context.Context, ref forge.ChangeRef) ([]forge.Comment, error) {
	var out []forge.Comment
	ics, err := c.issueComments(ctx, ref)
	if err != nil {
		return nil, err
	}
	for _, ic := range ics {
		id := strconv.FormatInt(ic.ID, 10)
		out = append(out, forge.Comment{ID: id, ThreadID: "comment-" + id, Author: ic.User.Login, Body: ic.Body, CreatedAt: ic.CreatedAt})
	}

	threads, err := c.reviewThreads(ctx, ref)
	if err != nil {
		return nil, err
	}
	for _, t := range threads {
		for _, n := range t.Comments.Nodes {
			cm := forge.Comment{
				ID: strconv.FormatInt(n.DatabaseID, 10), ThreadID: t.ID, Body: n.Body, CreatedAt: n.CreatedAt,
				Resolvable: true, Resolved: t.IsResolved, Path: n.Path, Line: n.Line,
			}
			if cm.Line == 0 {
				cm.Line = n.OriginalLine
			}
			if n.Author != nil {
				cm.Author = n.Author.Login
				// REST names an app "name[bot]"; GraphQL leaves the suffix out.
				if n.Author.Typename == "Bot" && !strings.HasSuffix(cm.Author, "[bot]") {
					cm.Author += "[bot]"
				}
			}
			out = append(out, cm)
		}
	}

	type review struct {
		ID          int64     `json:"id"`
		Body        string    `json:"body"`
		User        user      `json:"user"`
		SubmittedAt time.Time `json:"submitted_at"`
	}
	reviews, err := list[review](ctx, c, prPath(ref)+"/reviews", nil)
	if err != nil {
		return nil, err
	}
	for _, r := range reviews {
		if strings.TrimSpace(r.Body) == "" {
			continue
		}
		id := strconv.FormatInt(r.ID, 10)
		out = append(out, forge.Comment{ID: id, ThreadID: "review-" + id, Author: r.User.Login, Body: r.Body, CreatedAt: r.SubmittedAt})
	}
	slices.SortStableFunc(out, func(a, b forge.Comment) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return out, nil
}

// UpsertComment updates the oldest conversation comment written by Self whose
// body contains key, or creates a new one. Comments by other authors are
// never touched.
func (c *Client) UpsertComment(ctx context.Context, ref forge.ChangeRef, key, body string) error {
	if key == "" {
		return errors.New("github: upsert comment: empty key")
	}
	self, err := c.Self(ctx)
	if err != nil {
		return err
	}
	ics, err := c.issueComments(ctx, ref)
	if err != nil {
		return err
	}
	in := map[string]string{"body": body}
	for _, ic := range ics {
		if ic.User.Login == self && strings.Contains(ic.Body, key) {
			_, err := c.do(ctx, http.MethodPatch, repoPath(ref.Project)+"/issues/comments/"+strconv.FormatInt(ic.ID, 10), nil, in, nil)
			return err
		}
	}
	_, err = c.do(ctx, http.MethodPost, issuePath(ref)+"/comments", nil, in, nil)
	return err
}

// ResolveThread implements forge.Forge. threadID is the node id of a review
// thread, as ListComments returns it.
func (c *Client) ResolveThread(ctx context.Context, _ forge.ChangeRef, threadID string) error {
	const q = `mutation($id: ID!) { resolveReviewThread(input: {threadId: $id}) { thread { isResolved } } }`
	var out struct{}
	return c.gql(ctx, q, map[string]any{"id": threadID}, &out)
}

// PostFinding posts body as a review comment on the new side of f.File at
// f.Line. It refuses (wrapping forge.ErrSHAMismatch) when sha is no longer
// the head of the pull request.
//
// A finding is meant to be a review thread, which can be resolved. So when
// GitHub rejects the line (it is not part of the diff) or the finding has no
// line, body is posted as a review comment on the file as a whole, prefixed
// with the location. Only when that is rejected too, or there is no file, is
// it posted as a conversation comment, which is not a thread.
func (c *Client) PostFinding(ctx context.Context, ref forge.ChangeRef, sha string, f forge.Finding, body string) error {
	pr, err := c.getPR(ctx, ref)
	if err != nil {
		return err
	}
	if sha == "" || pr.Head.SHA != sha {
		return fmt.Errorf("github: post finding: head is %q, want %q: %w", pr.Head.SHA, sha, forge.ErrSHAMismatch)
	}
	// rejected reports whether GitHub refused the place of a review comment,
	// as opposed to failing for another reason.
	rejected := func(err error) bool {
		var ae *APIError
		return errors.As(err, &ae) && ae.Status == http.StatusUnprocessableEntity
	}
	if f.File != "" && f.Line > 0 {
		in := map[string]any{"body": body, "commit_id": sha, "path": f.File, "line": f.Line, "side": "RIGHT"}
		if _, err := c.do(ctx, http.MethodPost, prPath(ref)+"/comments", nil, in, nil); !rejected(err) {
			return err
		}
		body = fmt.Sprintf("`%s:%d` — %s", f.File, f.Line, body)
	} else if f.File != "" {
		body = fmt.Sprintf("`%s` — %s", f.File, body)
	}
	if f.File != "" {
		in := map[string]any{"body": body, "commit_id": sha, "path": f.File, "subject_type": "file"}
		if _, err := c.do(ctx, http.MethodPost, prPath(ref)+"/comments", nil, in, nil); !rejected(err) {
			return err
		}
	}
	_, err = c.do(ctx, http.MethodPost, issuePath(ref)+"/comments", nil, map[string]string{"body": body}, nil)
	return err
}

// Approve submits an approving review for sha.
//
// GitHub accepts a review for a commit that is no longer the head, so the
// head is checked before and after. If it moved in between, the review is
// dismissed again and forge.ErrSHAMismatch is returned.
func (c *Client) Approve(ctx context.Context, ref forge.ChangeRef, sha string) error {
	if sha == "" {
		return errors.New("github: approve: empty SHA")
	}
	pr, err := c.getPR(ctx, ref)
	if err != nil {
		return err
	}
	if pr.Head.SHA != sha {
		return fmt.Errorf("github: approve: %w (head is %s)", forge.ErrSHAMismatch, pr.Head.SHA)
	}
	var rev struct {
		ID int64 `json:"id"`
	}
	_, err = c.do(ctx, http.MethodPost, prPath(ref)+"/reviews", nil, map[string]string{"commit_id": sha, "event": "APPROVE"}, &rev)
	var ae *APIError
	if errors.As(err, &ae) {
		switch ae.Status {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
			if ae.Throttled {
				return err // a rate limit, not a refusal: the run can be repeated
			}
			return forge.Refused(fmt.Sprintf("github: approve refused: %d %s (the token needs write access to pull requests)", ae.Status, ae.Message), ae)
		case http.StatusUnprocessableEntity:
			// Also GitHub's answer when sha left the pull request between the
			// check above and the review: that is a moved head, not a refusal.
			if now, gerr := c.getPR(ctx, ref); gerr == nil && now.Head.SHA != sha {
				return fmt.Errorf("github: approve: %w (head moved to %s)", forge.ErrSHAMismatch, now.Head.SHA)
			}
			return forge.Refused(fmt.Sprintf("github: approve rejected: %d %s (GitHub refuses, for example, an author's approval of their own pull request)", ae.Status, ae.Message), ae)
		}
	}
	if err != nil {
		return err
	}
	after, err := c.getPR(ctx, ref)
	if err != nil {
		return fmt.Errorf("github: approve: approved, but could not confirm the head afterwards: %w", err)
	}
	if after.Head.SHA != sha {
		_, derr := c.do(ctx, http.MethodPut, prPath(ref)+"/reviews/"+strconv.FormatInt(rev.ID, 10)+"/dismissals", nil,
			map[string]string{"message": "The pull request changed while it was being approved.", "event": "DISMISS"}, nil)
		if derr != nil {
			// Not forge.ErrSHAMismatch: the approval is still there, so the
			// caller must not treat this as a clean refusal.
			return fmt.Errorf("github: approve: head moved to %s and the stale approval of %s could not be dismissed: %w", after.Head.SHA, sha, derr)
		}
		return fmt.Errorf("github: approve: %w (head moved to %s; approval dismissed)", forge.ErrSHAMismatch, after.Head.SHA)
	}
	return nil
}

// Merge merges the pull request at sha with a merge commit. GitHub itself
// refuses when the head has moved, which is reported as forge.ErrSHAMismatch.
func (c *Client) Merge(ctx context.Context, ref forge.ChangeRef, sha string) error {
	if sha == "" {
		return errors.New("github: merge: empty SHA") // GitHub would skip the head check
	}
	_, err := c.do(ctx, http.MethodPut, prPath(ref)+"/merge", nil, map[string]string{"sha": sha}, nil)
	var ae *APIError
	if !errors.As(err, &ae) {
		return err
	}
	switch ae.Status {
	case http.StatusConflict:
		return fmt.Errorf("github: merge: %w (%s)", forge.ErrSHAMismatch, ae.Message)
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		if ae.Throttled {
			return err // a rate limit, not a refusal
		}
		return forge.Refused(fmt.Sprintf("github: merge refused: %d %s (the token needs write access to the repository contents)", ae.Status, ae.Message), ae)
	case http.StatusMethodNotAllowed, http.StatusUnprocessableEntity:
		return forge.Refused(fmt.Sprintf("github: merge rejected: %d %s (not mergeable, blocked by branch protection, or merge commits are disabled)", ae.Status, ae.Message), ae)
	}
	return err
}

// PermissionOf maps the user's permission on the repository. Unknown users
// and non-collaborators get PermNone.
func (c *Client) PermissionOf(ctx context.Context, project, username string) (forge.Permission, error) {
	var p struct {
		Permission string `json:"permission"` // admin | write | read | none
		RoleName   string `json:"role_name"`  // admin | maintain | write | triage | read | custom
	}
	_, err := c.do(ctx, http.MethodGet, repoPath(project)+"/collaborators/"+url.PathEscape(username)+"/permission", nil, nil, &p)
	var ae *APIError
	if errors.As(err, &ae) && ae.Status == http.StatusNotFound {
		return forge.PermNone, nil
	}
	if err != nil {
		return forge.PermNone, err
	}
	switch {
	case p.Permission == "admin" || p.RoleName == "maintain":
		return forge.PermMaintain, nil
	case p.Permission == "write":
		return forge.PermWrite, nil
	case p.Permission == "read":
		return forge.PermRead, nil
	}
	return forge.PermNone, nil
}

// GitRemote returns the HTTPS clone URL of project and, when the client has a
// token, a basic-auth header line for git's http.extraHeader.
func (c *Client) GitRemote(_ context.Context, project string) (forge.GitRemote, error) {
	r := forge.GitRemote{URL: c.base + "/" + project + ".git"}
	if c.token != "" {
		r.AuthHeader = "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+c.token))
	}
	return r, nil
}
