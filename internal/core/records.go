package core

import (
	"time"

	"github.com/kjulin/firehose/internal/forge"
)

// The shapes of the files in the work directory. Text in them that came from
// the merge request (title, description, comments, logs) is untrusted, for
// the agents that read it as much as for the code.

// mrRec is the merge request as firehose last read it.
type mrRec struct {
	Project          string    `json:"project"`
	Number           int       `json:"number"`
	URL              string    `json:"url"`
	Title            string    `json:"title"`
	Description      string    `json:"description"`
	Author           string    `json:"author"`
	Reviewers        []string  `json:"reviewers"`
	Labels           []string  `json:"labels"`
	SourceBranch     string    `json:"source_branch"`
	TargetBranch     string    `json:"target_branch"`
	SourceProject    string    `json:"source_project,omitempty"`
	HeadSHA          string    `json:"head_sha"`
	BaseSHA          string    `json:"base_sha"` // merge base with the target branch
	Draft            bool      `json:"draft"`
	State            string    `json:"state"`
	HasConflicts     bool      `json:"has_conflicts"`
	ConflictsUnknown bool      `json:"conflicts_unknown,omitempty"`
	Firehose         string    `json:"firehose_account"` // the account firehose acts as
	SwitchedOff      Overrides `json:"switched_off_by_people"`
}

func newMRRec(cr forge.ChangeRequest, base, self string, over Overrides) mrRec {
	return mrRec{
		Project: cr.Ref.Project, Number: cr.Ref.IID, URL: cr.URL, Title: cr.Title, Description: cr.Description,
		Author: cr.Author, Reviewers: orEmpty(cr.Reviewers), Labels: orEmpty(cr.Labels),
		SourceBranch: cr.SourceBranch, TargetBranch: cr.TargetBranch, SourceProject: cr.SourceProject,
		HeadSHA: cr.HeadSHA, BaseSHA: base, Draft: cr.Draft, State: string(cr.State),
		HasConflicts: cr.HasConflicts, ConflictsUnknown: cr.ConflictsUnknown,
		Firehose: self, SwitchedOff: over,
	}
}

func (m mrRec) change() forge.ChangeRequest {
	return forge.ChangeRequest{
		Ref: forge.ChangeRef{Project: m.Project, IID: m.Number}, URL: m.URL, Title: m.Title, Description: m.Description,
		Author: m.Author, Reviewers: m.Reviewers, Labels: m.Labels,
		SourceBranch: m.SourceBranch, TargetBranch: m.TargetBranch, SourceProject: m.SourceProject,
		HeadSHA: m.HeadSHA, Draft: m.Draft, State: forge.State(m.State),
		HasConflicts: m.HasConflicts, ConflictsUnknown: m.ConflictsUnknown,
	}
}

// commentRec is one comment, oldest first in the file. Firehose's hidden
// markers are removed from the text. Notes the platform generated itself are
// left out, and so are comments with nothing left to read, unless they are
// part of a review thread: the approval gate counts those threads from this
// file, so none may go missing from it.
type commentRec struct {
	ID         string    `json:"id"`
	Thread     string    `json:"thread,omitempty"`
	Author     string    `json:"author"`
	ByFirehose bool      `json:"by_firehose,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	Path       string    `json:"path,omitempty"` // set for a comment on the diff
	Line       int       `json:"line,omitempty"`
	Resolvable bool      `json:"review_thread,omitempty"`
	Resolved   bool      `json:"resolved,omitempty"`
	Body       string    `json:"body"`
}

func newCommentRecs(comments []forge.Comment, self string) []commentRec {
	recs := []commentRec{}
	for _, c := range comments {
		body := stripMarkers(c.Body)
		if c.System || (body == "" && !c.Resolvable) {
			continue
		}
		recs = append(recs, commentRec{
			ID: c.ID, Thread: c.ThreadID, Author: c.Author, ByFirehose: c.Author == self, CreatedAt: c.CreatedAt,
			Path: c.Path, Line: c.Line, Resolvable: c.Resolvable, Resolved: c.Resolved, Body: body,
		})
	}
	return recs
}

func forgeComments(recs []commentRec) []forge.Comment {
	out := make([]forge.Comment, 0, len(recs))
	for _, c := range recs {
		out = append(out, forge.Comment{
			ID: c.ID, ThreadID: c.Thread, Author: c.Author, Body: c.Body, CreatedAt: c.CreatedAt,
			Path: c.Path, Line: c.Line, Resolvable: c.Resolvable, Resolved: c.Resolved,
		})
	}
	return out
}

// historyRec is what firehose recorded on this merge request before this run.
type historyRec struct {
	// Reviewed lists the earlier commits that have a recorded review.
	Reviewed []reviewedRec `json:"reviewed_commits"`
	// EarlierCostUSD is what the agents cost on other commits.
	EarlierCostUSD float64 `json:"earlier_cost_usd"`
	// AgentPass is the classifier agent's answer for this commit, when an
	// earlier run on it already asked.
	AgentPass *AgentPass `json:"agent_pass,omitempty"`
	// PostedFindings are the keys of the finding threads that exist.
	PostedFindings []string `json:"posted_findings"`
	// FixRoundsUsed counts the steward's commits on this merge request.
	FixRoundsUsed int `json:"fix_rounds_used"`
}

type reviewedRec struct {
	SHA       string `json:"sha"`
	Base      string `json:"base,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
}

// classifyRec is the tier and how it came about.
type classifyRec struct {
	Tier      string       `json:"tier"`
	Tiers     []string     `json:"tiers_lowest_to_highest"`
	Rules     []RuleHit    `json:"fired_rules"`
	AgentPass *AgentPass   `json:"agent_pass,omitempty"`
	Policy    *PolicyCheck `json:"policy_check,omitempty"` // only when the merge request changes the policy or its fixtures
}

// policyRec is what the policy and the operator allow on this merge request.
// Firehose enforces all of it; the file tells the agents what to expect.
type policyRec struct {
	Tier               string   `json:"tier"`
	Tiers              []string `json:"tiers_lowest_to_highest"`
	ApproveCeiling     string   `json:"highest_tier_firehose_may_approve"` // empty: none
	MergeCeiling       string   `json:"highest_tier_firehose_may_merge"`   // empty: none
	FixRoundsUsed      int      `json:"steward_fix_rounds_used"`
	FixRoundsMax       int      `json:"steward_fix_rounds_allowed"`
	StewardMayEdit     []string `json:"steward_may_edit"` // empty: any path not denied
	StewardMayNotEdit  []string `json:"steward_may_never_edit"`
	ApprovalNeedsGreen bool     `json:"approval_requires_green_ci"`
}

// reviewRec is the review of this commit.
type reviewRec struct {
	Round     int             `json:"round"` // 1 for the first review of the merge request
	Summary   string          `json:"summary"`
	Findings  []forge.Finding `json:"findings"`
	Base      string          `json:"base"`                // merge base the review was made against
	Truncated bool            `json:"truncated,omitempty"` // the review saw a diff that was cut short
}

// ciRec is the state of CI on the head commit.
type ciRec struct {
	State      string      `json:"state"` // none | running | green | red
	Pipeline   string      `json:"pipeline,omitempty"`
	URL        string      `json:"url,omitempty"`
	FailedJobs []failedJob `json:"failed_jobs"`
}

type failedJob struct {
	Name string `json:"name"`
	URL  string `json:"url,omitempty"`
	Log  string `json:"log_tail,omitempty"` // untrusted output
}

func newCIRec(ci forge.CIStatus) ciRec {
	rec := ciRec{State: string(ci.State), Pipeline: ci.PipelineID, URL: ci.URL, FailedJobs: []failedJob{}}
	for _, j := range ci.FailedJobs {
		rec.FailedJobs = append(rec.FailedJobs, failedJob{Name: j.Name, URL: j.URL, Log: j.Log})
	}
	return rec
}

// stewardRec is the steward's move.
type stewardRec struct {
	Move          string   `json:"move"` // fix | propose | escalate
	Summary       string   `json:"summary"`
	CommitMessage string   `json:"commit_message,omitempty"`
	Changed       []string `json:"changed_files"`    // what it left changed in the checkout
	Pushed        string   `json:"pushed,omitempty"` // the commit firehose made of a fix
}

// approverRec is the approver's verdict on the steward's proposal.
type approverRec struct {
	Verdict  string   `json:"verdict"` // approve | reject | escalate
	Reasons  []string `json:"reasons"`
	Fixable  bool     `json:"fixable"`
	Advisory bool     `json:"advisory,omitempty"` // the tier is above what firehose may approve; the verdict decides nothing
}

type spendRec struct {
	USD float64 `json:"usd"`
}

func orEmpty[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
