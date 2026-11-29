// Command firehose takes a merge request from opened to merged: it classifies
// risk, reviews, fixes, approves and optionally merges.
package main

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/kjulin/firehose/internal/classify"
	"github.com/kjulin/firehose/internal/config"
	"github.com/kjulin/firehose/internal/core"
	"github.com/kjulin/firehose/internal/diff"
	"github.com/kjulin/firehose/internal/events"
	"github.com/kjulin/firehose/internal/forge"
	"github.com/kjulin/firehose/internal/forge/github"
	"github.com/kjulin/firehose/internal/forge/gitlab"
	"github.com/kjulin/firehose/internal/runner"
	"github.com/kjulin/firehose/internal/runner/claudecode"
	"github.com/kjulin/firehose/internal/secrets"
	"github.com/kjulin/firehose/internal/workspace"
)

//go:embed skills
var skillFS embed.FS

// skillNames are the Claude Code skills shipped in the binary. The first is
// the entry point users are pointed to.
var skillNames = []string{"firehose-setup", "firehose-policy"}

func skillBody(name string) ([]byte, error) {
	return skillFS.ReadFile("skills/" + name + "/SKILL.md")
}

//go:embed starter.yml
var starterPolicy []byte

// version is set by the release build. A binary from "go install" takes it
// from the module information instead.
var version = "dev"

func init() {
	if version != "dev" {
		return
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		version = strings.TrimPrefix(bi.Main.Version, "v")
	}
}

// exitError carries a specific process exit code.
type exitError struct{ code int }

func (e exitError) Error() string { return fmt.Sprintf("exit %d", e.code) }

func main() {
	// Before anything else: make this process unreadable to same-user
	// processes, since it is about to hold the forge token.
	hardenErr := secrets.Harden()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	root := &cobra.Command{
		Use:           "firehose",
		Short:         "Agentic merge request pipeline: classify, review, fix, approve, merge",
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	var cfgPath string
	root.PersistentFlags().StringVar(&cfgPath, "config", "", "operator config file (default $FIREHOSE_CONFIG or ~/.config/firehose/config.yml)")
	loadOp := func() (*config.Operator, error) {
		if cfgPath != "" {
			return config.LoadOperator(cfgPath, true)
		}
		return config.LoadOperator(config.DefaultOperatorPath(), false)
	}

	root.AddCommand(runCmd(loadOp, hardenErr), watchCmd(loadOp, hardenErr), statusCmd(loadOp), classifyCmd(), rulesCmd(), configCmd(), initCmd(), doctorCmd(loadOp, hardenErr), skillCmd())

	err := root.ExecuteContext(ctx)
	var ee exitError
	switch {
	case err == nil:
	case errors.As(err, &ee):
		os.Exit(ee.code)
	default:
		fmt.Fprintln(os.Stderr, "firehose: "+err.Error())
		os.Exit(1)
	}
}

// session is a connected forge plus what is needed to keep its token safe.
type session struct {
	op      *config.Operator
	forge   forge.Forge
	ref     forge.ChangeRef
	host    string
	token   string
	source  string
	baseURL string
}

func connect(loadOp func() (*config.Operator, error), mrURL string) (*session, error) {
	op, err := loadOp()
	if err != nil {
		return nil, err
	}
	// The URL says which forge it is; forge.type in the operator config only
	// has to agree.
	kind, parse, cli, env := "gitlab", gitlab.ParseURL, "glab", "FIREHOSE_GITLAB_TOKEN"
	if strings.Contains(mrURL, "/pull/") && !strings.Contains(mrURL, "/merge_requests/") {
		kind, parse, cli, env = "github", github.ParseURL, "gh", "FIREHOSE_GITHUB_TOKEN"
	}
	if op.Forge.Type != "" && op.Forge.Type != kind {
		return nil, fmt.Errorf("%s looks like a %s URL but the operator config says forge.type %s", mrURL, kind, op.Forge.Type)
	}
	op.Forge.Type = kind
	if op.Forge.TokenEnv == "" {
		op.Forge.TokenEnv = env
	}
	base, ref, err := parse(mrURL)
	if err != nil {
		return nil, err
	}
	if op.Forge.URL != "" && strings.TrimRight(op.Forge.URL, "/") != base {
		return nil, fmt.Errorf("the URL is on %s but the operator config is for %s", base, op.Forge.URL)
	}
	u, _ := url.Parse(base)
	token, source, err := secrets.LoadToken(op.Forge.TokenEnv, op.Forge.TokenCommand, u.Host, cli)
	if err != nil {
		return nil, fmt.Errorf("no forge token: set %s, or forge.token_command in the operator config: %w", op.Forge.TokenEnv, err)
	}
	s := &session{op: op, ref: ref, host: u.Hostname(), token: token, source: source, baseURL: base}
	if kind == "github" {
		gh := github.New(base, token, nil)
		if op.Forge.StatusContext != "" {
			gh.StatusContext = op.Forge.StatusContext
		}
		gh.StatusAccounts = op.Forge.StatusAccounts
		gh.OwnRunID, gh.OwnWorkflow = actionsRun(os.Getenv, base, ref.Project)
		s.forge = gh
	} else {
		s.forge = gitlab.New(base, token, nil)
	}
	return s, nil
}

func runCmd(loadOp func() (*config.Operator, error), hardenErr error) *cobra.Command {
	var verbose, quiet, keep, dryRun bool
	var logFormat, policyPath string
	cmd := &cobra.Command{
		Use:   "run <merge request URL>",
		Short: "Run one iteration on a merge request",
		Long: `Run one iteration on a merge request: classify and review, wait for CI,
then approve and merge if the approver finds the commit ready, or else let
the steward fix it or hand it to a person.

Exit codes: 0 approved, merged or skipped; 10 run again, because the steward
pushed a fix or the head commit changed during the run; 20 escalated to a
human; 1 error.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) (err error) {
			ctx := cmd.Context()
			s, err := connect(loadOp, args[0])
			if err != nil {
				return err
			}
			level := events.Normal
			if verbose {
				level = events.Verbose
			}
			if quiet {
				level = events.Result
			}
			var sink events.Sink = &events.TextSink{W: os.Stdout}
			switch logFormat {
			case "text":
			case "json":
				sink = &events.JSONSink{W: os.Stdout}
			default:
				return fmt.Errorf("--log-format must be text or json")
			}
			var localPolicy []byte
			if policyPath != "" {
				if policyPath, err = filepath.Abs(policyPath); err != nil {
					return err
				}
				if localPolicy, err = os.ReadFile(policyPath); err != nil {
					return err
				}
			}
			out, err := iterate(ctx, s, s.ref, iterateOpts{
				terminal: events.Leveled{Sink: sink, Max: level}, hardenErr: hardenErr,
				keep: keep, dryRun: dryRun, localPolicy: localPolicy, policyPath: policyPath,
			})
			if err != nil {
				return err
			}
			if code := out.ExitCode(); code != 0 {
				return exitError{code}
			}
			return nil
		},
	}
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "also show agent reasoning")
	cmd.Flags().BoolVarP(&quiet, "quiet", "q", false, "print only the result line")
	cmd.Flags().StringVar(&logFormat, "log-format", "text", "text or json")
	cmd.Flags().StringVar(&policyPath, "policy", "", "use this local policy file instead of .firehose.yml on the target branch")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "write nothing to the merge request; print what would be posted instead")
	cmd.Flags().BoolVar(&keep, "keep", false, "keep the run directory (checkout, context files, agent transcripts)")
	cmd.MarkFlagsMutuallyExclusive("verbose", "quiet")
	return cmd
}

// actionsRun reports the GitHub Actions workflow run this process is a job
// of, from the variables every job gets: the ID of the run and the path of
// its workflow file. Both are zero outside GitHub Actions, and for a pull
// request that is not in the repository the job runs in (project, on the
// server at base): a run ID or a workflow path means nothing elsewhere.
func actionsRun(getenv func(string) string, base, project string) (runID int64, workflow string) {
	if getenv("GITHUB_ACTIONS") != "true" {
		return 0, ""
	}
	if repo := getenv("GITHUB_REPOSITORY"); repo == "" || !strings.EqualFold(repo, project) || !strings.EqualFold(strings.TrimRight(getenv("GITHUB_SERVER_URL"), "/"), base) {
		return 0, ""
	}
	runID, err := strconv.ParseInt(getenv("GITHUB_RUN_ID"), 10, 64)
	if err != nil || runID <= 0 {
		return 0, ""
	}
	// GITHUB_WORKFLOW_REF is "owner/repo/.github/workflows/x.yml@refs/heads/main".
	ref, _, _ := strings.Cut(getenv("GITHUB_WORKFLOW_REF"), "@")
	if repo := getenv("GITHUB_REPOSITORY"); repo != "" && strings.HasPrefix(ref, repo+"/") {
		workflow = strings.TrimPrefix(ref, repo+"/")
	}
	return runID, workflow
}

// iterateOpts is what differs between the callers of iterate.
type iterateOpts struct {
	terminal  events.Sink // what the terminal shows; nil for nothing. The log file always gets everything.
	hardenErr error
	keep      bool
	dryRun    bool

	localPolicy []byte
	policyPath  string
}

// iterate performs one iteration on ref with the session's forge and token:
// it opens the log directory, sets up the agent runner and calls core.Run.
func iterate(ctx context.Context, s *session, ref forge.ChangeRef, o iterateOpts) (out core.Outcome, err error) {
	ws := &workspace.Manager{StateDir: s.op.StateDir}
	logDir, err := ws.LogDir(ref.Project, ref.IID, time.Now())
	if err != nil {
		return out, err
	}
	logFile, err := os.OpenFile(filepath.Join(logDir, "run.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return out, err
	}
	defer logFile.Close()
	// The file always gets everything, whatever the terminal shows.
	fileSink := &events.TextSink{W: logFile, Layout: "2006-01-02 15:04:05"}
	sinks := events.Multi{fileSink}
	if o.terminal != nil {
		sinks = events.Multi{o.terminal, fileSink}
	}
	ev := events.New(sinks, events.Verbose)
	defer func() {
		var ee exitError
		if err != nil && !errors.As(err, &ee) {
			fileSink.Emit(events.Event{Time: time.Now(), Step: "error", Msg: err.Error()})
		}
	}()
	ev.Verbosef("firehose", "command: %s", strings.Join(os.Args, " "))
	ev.Infof("firehose", "logs in %s", logDir)
	if o.hardenErr != nil {
		ev.Infof("firehose", "warning: could not protect this process from same-user reads: %v", o.hardenErr)
	}
	ev.Verbosef("firehose", "forge token from %s", s.source)

	driver := claudecode.New(s.op.Claude.Path)
	driver.StripEnv = tokenEnvNames(s.op)
	driver.AllowUnixSockets = s.op.Sandbox.AllowUnixSockets
	driver.StripVals = []string{s.token}

	self, err := s.forge.Self(ctx)
	if err != nil {
		return out, err
	}
	if !s.op.ObserveMode() && personalLogin(s.source) {
		ev.Infof("firehose", "warning: acting with your personal login from %s (%s); approvals need a dedicated bot token", s.source, self)
	}
	out, err = core.Run(ctx, core.Deps{
		Forge:       s.forge,
		Runners:     map[string]runner.Runner{driver.Name(): driver},
		Workspace:   ws,
		LogDir:      logDir,
		Operator:    s.op,
		Events:      ev,
		Scrubber:    secrets.NewScrubber(s.token),
		CommitName:  "firehose",
		CommitEmail: fmt.Sprintf("%s@users.noreply.%s", self, s.host),
		ForgeHost:   s.host,
		DenyRead:    denyRead(s.op),
		KeepRun:     o.keep,
		DryRun:      o.dryRun,

		LocalPolicy:     o.localPolicy,
		LocalPolicyPath: o.policyPath,
	}, ref)
	if out.RunDir != "" {
		fmt.Fprintln(os.Stderr, "run directory kept: "+out.RunDir)
	}
	return out, err
}

// personalLogin reports whether the token came from a person's own login
// rather than from a variable or command set up for firehose.
func personalLogin(source string) bool {
	return source == "glab" || source == "gh" || source == "git-credential"
}

// tokenEnvNames are the environment variables never passed to an agent: the
// forge token, and anything else in this process's environment whose name
// looks like a credential. The agent CLI's own login variables are kept,
// because it cannot reach the model without them.
func tokenEnvNames(op *config.Operator) []string {
	names := []string{op.Forge.TokenEnv, "GIT_ASKPASS", "SSH_ASKPASS", "SSH_AUTH_SOCK"}
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		up := strings.ToUpper(name)
		if strings.HasPrefix(up, "ANTHROPIC_") || strings.HasPrefix(up, "CLAUDE_") || strings.HasPrefix(up, "AWS_BEARER_TOKEN_BEDROCK") {
			continue
		}
		for _, word := range []string{"TOKEN", "SECRET", "PASSWORD", "PASSWD", "CREDENTIAL", "API_KEY", "APIKEY", "PRIVATE_KEY", "ACCESS_KEY"} {
			if strings.Contains(up, word) {
				names = append(names, name)
				break
			}
		}
	}
	return names
}

// denyRead lists credential locations the steward's sandbox may not read.
func denyRead(op *config.Operator) []string {
	home, _ := os.UserHomeDir()
	out := []string{filepath.Join(op.StateDir, "mirrors"), filepath.Join(op.StateDir, "logs")}
	for _, p := range []string{".ssh", ".config/glab-cli", ".config/gh", ".config/firehose", ".git-credentials", ".netrc",
		".aws", ".azure", ".config/gcloud", ".kube", ".docker", ".gnupg", ".npmrc", ".pypirc", ".password-store"} {
		out = append(out, filepath.Join(home, p))
	}
	if p := config.DefaultOperatorPath(); p != "" {
		out = append(out, p)
	}
	return append(out, op.Sandbox.DenyRead...)
}

func statusCmd(loadOp func() (*config.Operator, error)) *cobra.Command {
	return &cobra.Command{
		Use:   "status <merge request URL>",
		Short: "Show what firehose has recorded on a merge request",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := connect(loadOp, args[0])
			if err != nil {
				return err
			}
			st, err := core.ReadStatus(cmd.Context(), s.forge, s.ref)
			if err != nil {
				return err
			}
			cr := st.Change
			fmt.Printf("%s!%d  %q  (%s)\n", cr.Ref.Project, cr.Ref.IID, cr.Title, cr.State)
			fmt.Printf("head     %s\n", cr.HeadSHA)
			if st.Current == nil {
				fmt.Println("firehose has not run on this commit")
			} else {
				printState(st.Current)
			}
			for _, o := range st.Older {
				fmt.Printf("\nearlier  %s  tier %s  %s\n", o.SHA[:min(8, len(o.SHA))], orDash(o.Tier), orDash(string(o.Result)))
			}
			return nil
		},
	}
}

func printState(s *core.State) {
	res := orDash(string(s.Result))
	if s.Result == "" {
		res = "in progress or interrupted"
	} else if s.Observe {
		res = "observe only, would be " + res
	}
	fmt.Printf("result   %s\n", res)
	if s.Reason != "" {
		fmt.Printf("reason   %s\n", s.Reason)
	}
	fmt.Printf("tier     %s\n", orDash(s.Tier))
	for _, r := range s.Rules {
		fmt.Printf("  rule   %s -> %s  %s\n", r.ID, r.Tier, r.Reason)
	}
	if s.Review != nil {
		fmt.Printf("review   %d findings\n", len(s.Review.Findings))
	}
	if s.Steward != nil {
		fmt.Printf("steward  %s\n", s.Steward.Move)
	}
	if s.Approver != nil {
		fmt.Printf("approver %s\n", s.Approver.Verdict)
	}
	if s.CostUSD > 0 {
		fmt.Printf("spend    $%.2f\n", s.CostUSD)
	}
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// readPolicy loads and fully validates a policy file from disk.
func readPolicy(path string) (*config.RepoPolicy, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	p, err := config.ParsePolicy(data)
	if err != nil {
		return nil, err
	}
	return p, classify.Validate(p)
}

func classifyCmd() *cobra.Command {
	var base, policyPath, author, target string
	var labels []string
	var draft bool
	cmd := &cobra.Command{
		Use:   "classify",
		Short: "Classify the local changes against a base branch (no network, no agent)",
		Long: `Compute the risk tier of the changes in the current git repository, compared
with the merge base of --base, and list the rules that fired.

This reads the policy from the working tree so you can try out rule changes.
A real run always reads the policy from the merge request's target branch.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			p, err := readPolicy(policyPath)
			if err != nil {
				return err
			}
			mb, err := exec.CommandContext(ctx, "git", "merge-base", base, "HEAD").Output()
			if err != nil {
				return fmt.Errorf("git merge-base %s HEAD failed; pass --base", base)
			}
			d, err := diff.FromWorkingTree(ctx, ".", strings.TrimSpace(string(mb)))
			if err != nil {
				return err
			}
			if target == "" {
				target = strings.TrimPrefix(base, "origin/")
			}
			facts := classify.ComputeFacts(d, classify.Meta{Author: author, Labels: labels, TargetBranch: target, Draft: draft}, p)
			if on, err := classify.Enabled(p, facts); err != nil {
				return err
			} else if !on {
				fmt.Println("enabled_when is false: firehose would skip this merge request")
			}
			out, err := classify.Evaluate(p, facts)
			if err != nil {
				return err
			}
			fmt.Printf("tier: %s   (%d files, +%d -%d)\n", out.Tier, len(d.Files), d.LinesAdded(), d.LinesDeleted())
			for _, f := range out.Fired {
				fmt.Printf("  %-28s %-10s %s\n", f.ID, f.Tier, f.Reason)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&base, "base", "origin/main", "branch the changes would merge into")
	cmd.Flags().StringVar(&policyPath, "policy", config.PolicyFile, "policy file to use")
	cmd.Flags().StringVar(&author, "author", "", "author username, for rules that use it")
	cmd.Flags().StringVar(&target, "target-branch", "", "target branch name, for rules that use it (default: from --base)")
	cmd.Flags().StringSliceVar(&labels, "label", nil, "merge request label, repeatable")
	cmd.Flags().BoolVar(&draft, "draft", false, "treat as a draft")
	return cmd
}

func rulesCmd() *cobra.Command {
	var policyPath string
	test := &cobra.Command{
		Use:   "test [fixture dir]",
		Short: "Run rule fixtures: a described change in, an expected tier out",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := filepath.Join(".firehose", "fixtures")
			if len(args) == 1 {
				dir = args[0]
			}
			p, err := readPolicy(policyPath)
			if err != nil {
				return err
			}
			results, err := classify.RunFixtures(p, dir)
			if err != nil {
				return err
			}
			failed := 0
			for _, r := range results {
				switch {
				case r.Err != nil:
					failed++
					fmt.Printf("FAIL %s: %v\n", r.Name, r.Err)
				case !r.OK:
					failed++
					fmt.Printf("FAIL %s: want tier %s, got %s\n", r.Name, r.Want, r.Got)
				default:
					fmt.Printf("ok   %s: %s\n", r.Name, r.Got)
				}
			}
			if len(results) == 0 {
				return fmt.Errorf("no fixtures in %s", dir)
			}
			if failed > 0 {
				return fmt.Errorf("%d of %d fixtures failed", failed, len(results))
			}
			return nil
		},
	}
	test.Flags().StringVar(&policyPath, "policy", config.PolicyFile, "policy file to use")
	cmd := &cobra.Command{Use: "rules", Short: "Work with classifier rules"}
	cmd.AddCommand(test)
	return cmd
}

func configCmd() *cobra.Command {
	validate := &cobra.Command{
		Use:   "validate [policy file]",
		Short: "Check a policy file: structure, tiers, ceilings and rule expressions",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			path := config.PolicyFile
			if len(args) == 1 {
				path = args[0]
			}
			p, err := readPolicy(path)
			if err != nil {
				return err
			}
			fmt.Printf("%s is valid: %d tiers, %d rules, approve up to %s, merge up to %s\n", path, len(p.Tiers), len(p.Classifier.Rules),
				orDash(p.Agents.Approver.MaxApproveTier), orDash(p.Agents.Approver.MaxMergeTier))
			return nil
		},
	}
	cmd := &cobra.Command{Use: "config", Short: "Work with the policy file"}
	cmd.AddCommand(validate)
	return cmd
}

func initCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "init",
		Short: "Write a starter " + config.PolicyFile,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			f, err := os.OpenFile(config.PolicyFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
			if err != nil {
				return err
			}
			defer f.Close()
			if _, err = f.Write(starterPolicy); err != nil {
				return err
			}
			fmt.Printf("wrote %s. It takes effect once it is on the target branch.\n", config.PolicyFile)
			return nil
		},
	}
}

func skillCmd() *cobra.Command {
	var project bool
	install := &cobra.Command{
		Use:   "install",
		Short: "Install the firehose skills for Claude Code",
		Long: `Install two Claude Code skills: firehose-setup walks through setting
firehose up for a repository, and firehose-policy helps write and test the
policy and explains results.

By default they are installed for your user (~/.claude/skills). With
--project they go into .claude/skills of the current directory, to be
committed and shared with the repository. Installing again updates them.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			base := ".claude"
			if !project {
				if base = os.Getenv("CLAUDE_CONFIG_DIR"); base == "" {
					home, err := os.UserHomeDir()
					if err != nil {
						return err
					}
					base = filepath.Join(home, ".claude")
				}
			}
			for _, name := range skillNames {
				body, err := skillBody(name)
				if err != nil {
					return err
				}
				dir := filepath.Join(base, "skills", name)
				path := filepath.Join(dir, "SKILL.md")
				verb := "installed"
				if old, err := os.ReadFile(path); err == nil {
					if bytes.Equal(old, body) {
						fmt.Printf("%s is already up to date\n", path)
						continue
					}
					verb = "updated"
				}
				if err := os.MkdirAll(dir, 0o755); err != nil {
					return err
				}
				if err := os.WriteFile(path, body, 0o644); err != nil {
					return err
				}
				fmt.Printf("%s %s\n", verb, path)
			}
			fmt.Printf("In Claude Code, open your repository and type /%s. If the command is not offered, restart Claude Code.\n", skillNames[0])
			return nil
		},
	}
	install.Flags().BoolVar(&project, "project", false, "install into ./.claude/skills instead of your user directory")
	show := &cobra.Command{
		Use:       "show [" + strings.Join(skillNames, "|") + "]",
		Short:     "Print a skill (default: " + skillNames[0] + ")",
		Args:      cobra.MatchAll(cobra.MaximumNArgs(1), cobra.OnlyValidArgs),
		ValidArgs: skillNames,
		RunE: func(cmd *cobra.Command, args []string) error {
			name := skillNames[0]
			if len(args) == 1 {
				name = args[0]
			}
			body, err := skillBody(name)
			if err != nil {
				return err
			}
			_, err = os.Stdout.Write(body)
			return err
		},
	}
	cmd := &cobra.Command{Use: "skill", Short: "Install the Claude Code skills that set up and configure firehose"}
	cmd.AddCommand(install, show)
	return cmd
}

func doctorCmd(loadOp func() (*config.Operator, error), hardenErr error) *cobra.Command {
	return &cobra.Command{
		Use:   "doctor [merge request URL]",
		Short: "Check that this machine can run firehose",
		Long:  "Check git, the agent CLI and its sandbox. With a merge request URL, also check the forge token.",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			bad := 0
			report := func(ok bool, name, detail string) {
				mark := "ok  "
				if !ok {
					mark = "FAIL"
					bad++
				}
				fmt.Printf("%s %-14s %s\n", mark, name, detail)
			}
			op, err := loadOp()
			if err != nil {
				return err
			}
			report(true, "mode", map[bool]string{true: "observe (nothing is pushed, approved or merged)", false: "live"}[op.ObserveMode()])

			gv, err := exec.CommandContext(ctx, "git", "--version").Output()
			report(err == nil, "git", strings.TrimSpace(string(gv)))

			if runtime.GOOS == "linux" {
				report(hardenErr == nil, "process guard", errOr(hardenErr, "this process is not readable by same-user processes"))
			} else {
				report(true, "process guard", "not available on "+runtime.GOOS)
			}

			drv := claudecode.New(op.Claude.Path)
			drv.AllowUnixSockets = op.Sandbox.AllowUnixSockets
			h, err := drv.Check(ctx)
			if err != nil {
				report(false, "claude", err.Error())
			} else {
				report(true, "claude", h.Version+", project config isolation: "+h.Mode)
				report(h.SandboxOK, "sandbox", h.SandboxDetail)
			}

			if len(args) == 1 {
				s, err := connect(loadOp, args[0])
				if err != nil {
					report(false, "forge token", err.Error())
				} else if self, err := s.forge.Self(ctx); err != nil {
					report(false, "forge token", err.Error())
				} else {
					report(true, "forge token", fmt.Sprintf("from %s, acts as %s on %s", s.source, self, s.host))
					perm, err := s.forge.PermissionOf(ctx, s.ref.Project, self)
					need := forge.PermRead
					if !op.ObserveMode() {
						need = forge.PermWrite
					}
					report(err == nil && perm >= need, "forge access", fmt.Sprintf("%s on %s", permName(perm), s.ref.Project))
				}
			}
			if bad > 0 {
				return fmt.Errorf("%d check(s) failed", bad)
			}
			return nil
		},
	}
}

func errOr(err error, ok string) string {
	if err != nil {
		return err.Error()
	}
	return ok
}

func permName(p forge.Permission) string {
	switch p {
	case forge.PermMaintain:
		return "maintain access"
	case forge.PermWrite:
		return "write access"
	case forge.PermRead:
		return "read access"
	}
	return "no access"
}
