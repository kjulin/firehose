// Package config holds the two configuration files: the repo policy
// (.firehose.yml on the target branch, owned by the team) and the operator
// config (on the machine running firehose). Operator limits cap repo policy.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	PolicyFile = ".firehose.yml"
	PolicyDir  = ".firehose/"
)

// ---- Repo policy ----

type RepoPolicy struct {
	EnabledWhen string     `yaml:"enabled_when"`
	Tiers       []string   `yaml:"tiers"`
	Classifier  Classifier `yaml:"classifier"`
	Agents      Agents     `yaml:"agents"`
	CITimeout   Duration   `yaml:"ci_timeout"`
	CIFiles     []string   `yaml:"ci_files"` // globs for CI definitions; always protected
	Budget      Budget     `yaml:"budget"`
	Escalation  Escalation `yaml:"escalation"`
}

type Classifier struct {
	Migrations []string `yaml:"migrations"` // globs behind diff.migrations_changed
	Rules      []Rule   `yaml:"rules"`
	AgentPass  bool     `yaml:"agent_pass"`
}

type Rule struct {
	ID     string `yaml:"id"`
	Tier   string `yaml:"tier"`
	When   string `yaml:"when"`
	Reason string `yaml:"reason"`
}

// AgentSpec selects a runner and its settings for a role.
type AgentSpec struct {
	Runner string               `yaml:"runner"`
	Model  string               `yaml:"model"`
	Effort string               `yaml:"effort"`
	Prompt string               `yaml:"prompt"` // path on the target branch overriding the embedded prompt
	ByTier map[string]AgentSpec `yaml:"by_tier"`
}

type Agents struct {
	Default    AgentSpec    `yaml:"default"`
	Classifier AgentSpec    `yaml:"classifier"`
	Reviewer   AgentSpec    `yaml:"reviewer"`
	Steward    StewardSpec  `yaml:"steward"`
	Approver   ApproverSpec `yaml:"approver"`
}

type StewardSpec struct {
	AgentSpec     `yaml:",inline"`
	MaxEditRounds *int  `yaml:"max_edit_rounds"`
	Paths         Paths `yaml:"paths"`
}

type Paths struct {
	Allow []string `yaml:"allow"`
	Deny  []string `yaml:"deny"`
}

type ApproverSpec struct {
	AgentSpec      `yaml:",inline"`
	MaxApproveTier string `yaml:"max_approve_tier"` // empty = never approve
	MaxMergeTier   string `yaml:"max_merge_tier"`   // empty = never merge
	Require        struct {
		CIGreen *bool `yaml:"ci_green"`
	} `yaml:"require"`
}

type Budget struct {
	PerCallUSD float64 `yaml:"per_call_usd"`
	PerRunUSD  float64 `yaml:"per_run_usd"` // all agents of one run together
}

type Escalation struct {
	Mention []string `yaml:"mention"` // author | reviewers | or a literal username
}

// Duration parses "60m" style values from YAML.
type Duration time.Duration

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	v, err := time.ParseDuration(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: invalid duration %q", n.Line, n.Value)
	}
	*d = Duration(v)
	return nil
}

// ParsePolicy parses and validates structure. CEL expressions are compiled
// separately by classify.Validate.
func ParsePolicy(data []byte) (*RepoPolicy, error) {
	var p RepoPolicy
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("%s: %w", PolicyFile, err)
	}
	p.applyDefaults()
	if err := p.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", PolicyFile, err)
	}
	return &p, nil
}

func (p *RepoPolicy) applyDefaults() {
	if len(p.Tiers) == 0 {
		p.Tiers = []string{"low", "medium", "high", "critical"}
	}
	if p.CITimeout == 0 {
		p.CITimeout = Duration(60 * time.Minute)
	}
	if len(p.CIFiles) == 0 {
		p.CIFiles = []string{".gitlab-ci.yml", ".gitlab/ci/**", ".github/workflows/**"}
	}
	if p.Agents.Default.Runner == "" {
		p.Agents.Default.Runner = "claude-code"
	}
	if len(p.Escalation.Mention) == 0 {
		p.Escalation.Mention = []string{"author"}
	}
}

func (p *RepoPolicy) Validate() error {
	var errs []error
	seen := map[string]bool{}
	for _, t := range p.Tiers {
		if t == "" || seen[t] {
			errs = append(errs, fmt.Errorf("tiers: empty or duplicate tier %q", t))
		}
		seen[t] = true
	}
	ids := map[string]bool{}
	for i, r := range p.Classifier.Rules {
		if r.ID == "" || ids[r.ID] {
			errs = append(errs, fmt.Errorf("classifier.rules[%d]: missing or duplicate id %q", i, r.ID))
		}
		ids[r.ID] = true
		if !seen[r.Tier] {
			errs = append(errs, fmt.Errorf("classifier.rules[%s]: unknown tier %q", r.ID, r.Tier))
		}
		if r.When == "" {
			errs = append(errs, fmt.Errorf("classifier.rules[%s]: missing when", r.ID))
		}
	}
	a := p.Agents.Approver
	if a.MaxApproveTier != "" && !seen[a.MaxApproveTier] {
		errs = append(errs, fmt.Errorf("agents.approver.max_approve_tier: unknown tier %q", a.MaxApproveTier))
	}
	if a.MaxMergeTier != "" && !seen[a.MaxMergeTier] {
		errs = append(errs, fmt.Errorf("agents.approver.max_merge_tier: unknown tier %q", a.MaxMergeTier))
	}
	if a.MaxMergeTier != "" && seen[a.MaxMergeTier] &&
		(a.MaxApproveTier == "" || p.TierIndex(a.MaxMergeTier) > p.TierIndex(a.MaxApproveTier)) {
		errs = append(errs, errors.New("agents.approver.max_merge_tier must be at or below max_approve_tier"))
	}
	if r := p.Agents.Steward.MaxEditRounds; r != nil && *r < 0 {
		errs = append(errs, errors.New("agents.steward.max_edit_rounds must be >= 0"))
	}
	for name, spec := range map[string]AgentSpec{
		"default": p.Agents.Default, "classifier": p.Agents.Classifier, "reviewer": p.Agents.Reviewer,
		"steward": p.Agents.Steward.AgentSpec, "approver": p.Agents.Approver.AgentSpec,
	} {
		for t := range spec.ByTier {
			if !seen[t] {
				errs = append(errs, fmt.Errorf("agents.%s.by_tier: unknown tier %q", name, t))
			}
		}
	}
	return errors.Join(errs...)
}

// TierIndex returns the position of a tier, or -1 if unknown.
func (p *RepoPolicy) TierIndex(t string) int { return slices.Index(p.Tiers, t) }

// TopTier is the highest tier.
func (p *RepoPolicy) TopTier() string { return p.Tiers[len(p.Tiers)-1] }

// Raise returns the higher of the two tiers. An unknown proposal is ignored,
// so an agent can never lower or corrupt a tier.
func (p *RepoPolicy) Raise(current, proposed string) string {
	if p.TierIndex(proposed) > p.TierIndex(current) {
		return proposed
	}
	return current
}

// WithinCeiling reports whether tier is at or below ceiling. An empty ceiling
// allows nothing.
func (p *RepoPolicy) WithinCeiling(tier, ceiling string) bool {
	ti, ci := p.TierIndex(tier), p.TierIndex(ceiling)
	return ti >= 0 && ci >= 0 && ti <= ci
}

// MaxEditRounds defaults to 3.
func (p *RepoPolicy) MaxEditRounds() int {
	if r := p.Agents.Steward.MaxEditRounds; r != nil {
		return *r
	}
	return 3
}

// RequireCIGreen defaults to true.
func (p *RepoPolicy) RequireCIGreen() bool {
	if v := p.Agents.Approver.Require.CIGreen; v != nil {
		return *v
	}
	return true
}

// ProtectedGlobs are paths that force the top tier and that the steward may
// never change: the policy itself and the CI definitions.
func (p *RepoPolicy) ProtectedGlobs() []string {
	return append([]string{PolicyFile, PolicyDir + "**"}, p.CIFiles...)
}

// Agent resolves the effective spec for a role at a tier:
// default <- role <- role.by_tier[tier].
func (p *RepoPolicy) Agent(role, tier string) AgentSpec {
	var r AgentSpec
	switch role {
	case "classifier":
		r = p.Agents.Classifier
	case "reviewer":
		r = p.Agents.Reviewer
	case "steward":
		r = p.Agents.Steward.AgentSpec
	case "approver":
		r = p.Agents.Approver.AgentSpec
	}
	out := overlay(p.Agents.Default, r)
	if d, ok := p.Agents.Default.ByTier[tier]; ok {
		out = overlay(out, d)
	}
	if t, ok := r.ByTier[tier]; ok {
		out = overlay(out, t)
	}
	out.ByTier = nil
	return out
}

func overlay(base, over AgentSpec) AgentSpec {
	if over.Runner != "" {
		base.Runner = over.Runner
	}
	if over.Model != "" {
		base.Model = over.Model
	}
	if over.Effort != "" {
		base.Effort = over.Effort
	}
	if over.Prompt != "" {
		base.Prompt = over.Prompt
	}
	return base
}

// ---- Operator config ----

type Operator struct {
	Forge struct {
		Type         string `yaml:"type"`          // gitlab | github; default: taken from the URL
		URL          string `yaml:"url"`           // default: taken from the MR URL
		TokenEnv     string `yaml:"token_env"`     // default FIREHOSE_GITLAB_TOKEN or FIREHOSE_GITHUB_TOKEN
		TokenCommand string `yaml:"token_command"` // shell command printing the token
		// StatusContext names firehose's line in the checks of a commit; default "firehose".
		StatusContext string `yaml:"status_context"`
		// StatusAccounts are other accounts whose status under StatusContext
		// is firehose's own and so is not CI; default: only the token's account.
		StatusAccounts []string `yaml:"status_accounts"`
	} `yaml:"forge"`
	Observe *bool `yaml:"observe"` // default true: post verdicts, never push/approve/merge
	Limits  struct {
		MaxApproveTier string `yaml:"max_approve_tier"`
		MaxMergeTier   string `yaml:"max_merge_tier"`
	} `yaml:"limits"`
	Sandbox struct {
		NetworkAllow []string `yaml:"network_allow"`
		DenyRead     []string `yaml:"deny_read"` // extra paths, added to the built-in list
		// AllowUnixSockets runs the steward's sandbox without its seccomp
		// helper. Needed on hosts where AppArmor blocks nested user namespaces
		// (Ubuntu 24.04+ by default). Weaker: sandboxed commands can connect to
		// unix sockets on the host that are not hidden by deny_read.
		AllowUnixSockets bool `yaml:"allow_unix_sockets"`
	} `yaml:"sandbox"`
	Claude struct {
		Path string `yaml:"path"` // default: "claude" on PATH
	} `yaml:"claude"`
	EscalationHook string `yaml:"escalation_hook"`
	StateDir       string `yaml:"state_dir"`
	// Watch is for "firehose watch"; its flags and arguments take precedence.
	Watch struct {
		Repos    []string `yaml:"repos"`    // web addresses of the repositories to poll
		Interval Duration `yaml:"interval"` // time between polls; default 1m
		Parallel int      `yaml:"parallel"` // iterations running at once; default 2
	} `yaml:"watch"`
}

// DefaultOperatorPath is $FIREHOSE_CONFIG or ~/.config/firehose/config.yml.
func DefaultOperatorPath() string {
	if p := os.Getenv("FIREHOSE_CONFIG"); p != "" {
		return p
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "firehose", "config.yml")
}

// LoadOperator reads the operator config. A missing file at the default
// location yields defaults; a missing explicitly-named file is an error.
func LoadOperator(path string, explicit bool) (*Operator, error) {
	var o Operator
	if path != "" {
		data, err := os.ReadFile(path)
		switch {
		case err == nil:
			dec := yaml.NewDecoder(bytes.NewReader(data))
			dec.KnownFields(true)
			if err := dec.Decode(&o); err != nil {
				return nil, fmt.Errorf("%s: %w", path, err)
			}
		case os.IsNotExist(err) && !explicit:
		default:
			return nil, err
		}
	}
	switch o.Forge.Type {
	case "", "gitlab", "github":
	default:
		return nil, fmt.Errorf("forge.type %q is not supported (gitlab or github)", o.Forge.Type)
	}
	if o.Claude.Path == "" {
		o.Claude.Path = "claude"
	}
	if o.StateDir == "" {
		base := os.Getenv("XDG_STATE_HOME")
		if base == "" {
			home, _ := os.UserHomeDir()
			base = filepath.Join(home, ".local", "state")
		}
		o.StateDir = filepath.Join(base, "firehose")
	}
	return &o, nil
}

// ObserveMode defaults to true.
func (o *Operator) ObserveMode() bool { return o.Observe == nil || *o.Observe }

// EffectiveCeilings returns the approve and merge ceilings after operator
// limits are applied. Operator limits can only lower what the policy grants.
func EffectiveCeilings(p *RepoPolicy, o *Operator) (approve, merge string) {
	approve = lower(p, p.Agents.Approver.MaxApproveTier, o.Limits.MaxApproveTier)
	merge = lower(p, p.Agents.Approver.MaxMergeTier, o.Limits.MaxMergeTier)
	merge = lower(p, merge, approve)
	if approve == "" {
		merge = ""
	}
	return
}

// lower returns the lower of a policy ceiling and a cap. Empty policy ceiling
// means "nothing allowed" and stays empty; empty cap means "no cap". A cap that
// names an unknown tier allows nothing.
func lower(p *RepoPolicy, ceiling, limit string) string {
	if ceiling == "" || limit == "" {
		return ceiling
	}
	li := p.TierIndex(limit)
	if li < 0 {
		return ""
	}
	if li < p.TierIndex(ceiling) {
		return limit
	}
	return ceiling
}
