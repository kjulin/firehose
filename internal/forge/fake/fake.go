// Package fake provides an in-memory forge.Forge for tests of the core.
package fake

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kjulin/firehose/internal/forge"
)

var _ forge.Forge = (*Forge)(nil)

// PostedFinding records one PostFinding call.
type PostedFinding struct {
	SHA     string
	Finding forge.Finding
	Body    string
}

// PostedStatus records one SetStatus call.
type PostedStatus struct {
	SHA    string
	Status forge.CommitStatus
}

// Forge is a forge.Forge driven by its fields. Its methods are safe for
// concurrent use; set or read the fields directly only while no method runs,
// or use the helper methods.
type Forge struct {
	SelfName   string
	Change     forge.ChangeRequest // returned by GetChange
	Comments   []forge.Comment
	CI         map[string][]forge.CIStatus // per SHA: each CIStatus call pops the front; the last element repeats; missing SHA -> CINone
	Perms      map[string]forge.Permission // by username
	Remote     forge.GitRemote
	Approved   []string // SHAs approved
	Merged     []string // SHAs merged
	Findings   []PostedFinding
	Statuses   []PostedStatus   // every SetStatus call, in order
	Err        map[string]error // method name -> error to return, e.g. "Approve"
	OnCIStatus func(n int)      // called on each CIStatus call with the 1-based call count, before the status is read
	OnApprove  func()           // called on each Approve call, before the head is checked
	OnMerge    func()           // called on each Merge call, before the head is checked

	mu      sync.Mutex
	nextID  int
	ciCalls int
}

// New returns a fake holding cr, acting as the user "firehose-bot".
func New(cr forge.ChangeRequest) *Forge {
	return &Forge{
		SelfName: "firehose-bot",
		Change:   cr,
		CI:       map[string][]forge.CIStatus{},
		Perms:    map[string]forge.Permission{},
		Err:      map[string]error{},
	}
}

// SetHead simulates a push: the change's head becomes sha.
func (f *Forge) SetHead(sha string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Change.HeadSHA = sha
}

// AddComment adds a plain comment with a generated ID and timestamp.
func (f *Forge) AddComment(author, body string) forge.Comment {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.add(forge.Comment{Author: author, Body: body})
}

// AddThread adds a resolvable review thread with a generated ID and timestamp.
func (f *Forge) AddThread(author, body string, resolved bool) forge.Comment {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.add(forge.Comment{Author: author, Body: body, Resolvable: true, Resolved: resolved})
}

// add fills in ID, thread and a strictly increasing timestamp. f.mu is held.
func (f *Forge) add(c forge.Comment) forge.Comment {
	f.nextID++
	c.ID = strconv.Itoa(f.nextID)
	c.ThreadID = "thread-" + c.ID
	c.CreatedAt = time.Date(2026, 1, 1, 0, 0, f.nextID, 0, time.UTC)
	f.Comments = append(f.Comments, c)
	return c
}

// Self implements forge.Forge.
func (f *Forge) Self(context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.SelfName, f.Err["Self"]
}

// ListOpen implements forge.Forge: the one change request, while it is open.
func (f *Forge) ListOpen(_ context.Context, project string) ([]forge.ChangeRef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.Err["ListOpen"]; err != nil {
		return nil, err
	}
	if f.Change.State != forge.StateOpen || f.Change.Ref.Project != project {
		return nil, nil
	}
	return []forge.ChangeRef{f.Change.Ref}, nil
}

// GetChange implements forge.Forge.
func (f *Forge) GetChange(context.Context, forge.ChangeRef) (forge.ChangeRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.Err["GetChange"]; err != nil {
		return forge.ChangeRequest{}, err
	}
	return f.Change, nil
}

// ListComments implements forge.Forge. It returns a copy.
func (f *Forge) ListComments(context.Context, forge.ChangeRef) ([]forge.Comment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.Err["ListComments"]; err != nil {
		return nil, err
	}
	return slices.Clone(f.Comments), nil
}

// UpsertComment implements forge.Forge: it updates the first comment by
// SelfName containing key, or appends a new comment by SelfName.
func (f *Forge) UpsertComment(_ context.Context, _ forge.ChangeRef, key, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.Err["UpsertComment"]; err != nil {
		return err
	}
	for i, c := range f.Comments {
		if c.Author == f.SelfName && !c.System && strings.Contains(c.Body, key) {
			f.Comments[i].Body = body
			return nil
		}
	}
	f.add(forge.Comment{Author: f.SelfName, Body: body})
	return nil
}

// PostFinding implements forge.Forge. Like the real forge it refuses a sha
// that is not the head.
func (f *Forge) PostFinding(_ context.Context, _ forge.ChangeRef, sha string, fi forge.Finding, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.Err["PostFinding"]; err != nil {
		return err
	}
	if err := f.checkHead("post finding", sha); err != nil {
		return err
	}
	f.Findings = append(f.Findings, PostedFinding{SHA: sha, Finding: fi, Body: body})
	// As on a real forge, a finding is a review thread that later reads return.
	f.add(forge.Comment{Author: f.SelfName, Body: body, Path: fi.File, Line: fi.Line, Resolvable: true})
	return nil
}

// CIStatus implements forge.Forge.
func (f *Forge) CIStatus(_ context.Context, _ forge.ChangeRef, sha string) (forge.CIStatus, error) {
	f.mu.Lock()
	f.ciCalls++
	n, hook := f.ciCalls, f.OnCIStatus
	f.mu.Unlock()
	if hook != nil {
		hook(n) // unlocked so the hook may call SetHead and friends
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.Err["CIStatus"]; err != nil {
		return forge.CIStatus{}, err
	}
	q := f.CI[sha]
	if len(q) == 0 {
		return forge.CIStatus{State: forge.CINone}, nil
	}
	if len(q) > 1 {
		f.CI[sha] = q[1:]
	}
	return q[0], nil
}

// SetStatus implements forge.Forge. The recorded statuses never show up in
// CIStatus. Like a real forge, it writes nothing once ctx is done.
func (f *Forge) SetStatus(ctx context.Context, _ forge.ChangeRef, sha string, s forge.CommitStatus) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.Err["SetStatus"]; err != nil {
		return err
	}
	f.Statuses = append(f.Statuses, PostedStatus{SHA: sha, Status: s})
	return nil
}

// Approve implements forge.Forge.
func (f *Forge) Approve(_ context.Context, _ forge.ChangeRef, sha string) error {
	if f.OnApprove != nil {
		f.OnApprove() // unlocked so the hook may call SetHead and friends
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.Err["Approve"]; err != nil {
		return err
	}
	if err := f.checkHead("approve", sha); err != nil {
		return err
	}
	f.Approved = append(f.Approved, sha)
	return nil
}

// Merge implements forge.Forge. A successful merge sets the state to merged.
func (f *Forge) Merge(_ context.Context, _ forge.ChangeRef, sha string) error {
	if f.OnMerge != nil {
		f.OnMerge() // unlocked so the hook may call SetHead and friends
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.Err["Merge"]; err != nil {
		return err
	}
	if err := f.checkHead("merge", sha); err != nil {
		return err
	}
	f.Merged = append(f.Merged, sha)
	f.Change.State = forge.StateMerged
	return nil
}

func (f *Forge) checkHead(action, sha string) error {
	if sha != f.Change.HeadSHA {
		return fmt.Errorf("fake: %s %q, head is %q: %w", action, sha, f.Change.HeadSHA, forge.ErrSHAMismatch)
	}
	return nil
}

// ResolveThread implements forge.Forge.
func (f *Forge) ResolveThread(_ context.Context, _ forge.ChangeRef, threadID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.Err["ResolveThread"]; err != nil {
		return err
	}
	found := false
	for i := range f.Comments {
		if c := &f.Comments[i]; c.ThreadID == threadID && c.Resolvable {
			c.Resolved, found = true, true
		}
	}
	if !found {
		return fmt.Errorf("fake: no review thread %q", threadID)
	}
	return nil
}

// PermissionOf implements forge.Forge. Users missing from Perms get PermNone.
func (f *Forge) PermissionOf(_ context.Context, _, user string) (forge.Permission, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Perms[user], f.Err["PermissionOf"]
}

// GitRemote implements forge.Forge.
func (f *Forge) GitRemote(context.Context, string) (forge.GitRemote, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Remote, f.Err["GitRemote"]
}
