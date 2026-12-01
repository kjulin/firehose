package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/kjulin/firehose/internal/config"
	"github.com/kjulin/firehose/internal/core"
	"github.com/kjulin/firehose/internal/events"
	"github.com/kjulin/firehose/internal/forge"
	"github.com/kjulin/firehose/internal/guard"
	"github.com/kjulin/firehose/internal/watch"
)

func watchCmd(loadOp func() (*config.Operator, error), hardenErr error) *cobra.Command {
	var interval time.Duration
	var parallel int
	var once, verbose bool
	cmd := &cobra.Command{
		Use:   "watch [repository URL...]",
		Short: "Poll repositories and run an iteration on every merge request that is due",
		Long: `Poll repositories for open merge requests and run an iteration on each one
that is due: one firehose has not run on yet, or one that changed since its
last run (a push, a comment, a label, the description, CI).

Repositories are given as web addresses, such as https://github.com/owner/repo,
on the command line or as watch.repos in the operator config. Merge requests
the policy does not enable are skipped, as with "firehose run".

It runs until interrupted. Running iterations are then stopped; the next start
picks up where the merge requests stand. A run that fails is tried again
after a growing delay, three times at most, until the merge request changes.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			op, err := loadOp()
			if err != nil {
				return err
			}
			repos := args
			if len(repos) == 0 {
				repos = op.Watch.Repos
			}
			if len(repos) == 0 {
				return fmt.Errorf("no repository to watch: give one or more repository URLs, or set watch.repos in the operator config")
			}
			if !cmd.Flags().Changed("interval") && op.Watch.Interval > 0 {
				interval = time.Duration(op.Watch.Interval)
			}
			if !cmd.Flags().Changed("parallel") && op.Watch.Parallel > 0 {
				parallel = op.Watch.Parallel
			}
			if interval < 10*time.Second {
				return fmt.Errorf("the poll interval must be at least 10s, got %s", interval)
			}
			if parallel < 1 {
				return fmt.Errorf("--parallel must be at least 1")
			}

			out := &events.TextSink{W: os.Stdout}
			logf := func(format string, a ...any) {
				out.Emit(events.Event{Time: time.Now(), Step: "watch", Msg: fmt.Sprintf(format, a...)})
			}
			w := &watcher{sessions: map[string]*session{}, hardenErr: hardenErr}
			if verbose {
				w.terminal = out
			}
			for _, repo := range repos {
				mrURL, err := anyMergeRequestURL(op.Forge.Type, repo)
				if err != nil {
					return err
				}
				s, err := connect(loadOp, mrURL)
				if err != nil {
					return err
				}
				if _, dup := w.sessions[s.ref.Project]; dup {
					return fmt.Errorf("%s is listed twice", s.ref.Project)
				}
				self, err := s.forge.Self(ctx)
				if err != nil {
					return fmt.Errorf("%s: %w", repo, err)
				}
				w.sessions[s.ref.Project] = s
				w.projects = append(w.projects, s.ref.Project)
				mode := "live"
				if s.op.ObserveMode() {
					mode = "observe mode"
				}
				logf("watching %s/%s as %s, %s", s.baseURL, s.ref.Project, self, mode)
				if !s.op.ObserveMode() && personalLogin(s.source) {
					logf("warning: acting with your personal login from %s; approvals need a dedicated bot token", s.source)
				}
			}
			logf("polling every %s, at most %d iterations at once", interval, parallel)
			err = watch.Loop(ctx, watch.Config{Interval: interval, Parallel: parallel, Once: once, Log: logf}, w)
			if ctx.Err() != nil {
				logf("stopped")
			}
			return err
		},
	}
	cmd.Flags().DurationVar(&interval, "interval", time.Minute, "time between polls")
	cmd.Flags().IntVar(&parallel, "parallel", 2, "iterations running at once")
	cmd.Flags().BoolVar(&once, "once", false, "poll once, wait for the iterations that starts, and exit")
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "also show the events of each iteration")
	return cmd
}

// watcher is watch.Ops over the real forge and the real iteration.
type watcher struct {
	sessions  map[string]*session // by project
	projects  []string            // in the order given
	terminal  *events.TextSink    // nil unless verbose
	hardenErr error
}

func (w *watcher) List(ctx context.Context) ([]forge.ChangeRef, error) {
	var all []forge.ChangeRef
	var errs []error
	for _, p := range w.projects {
		refs, err := w.sessions[p].forge.ListOpen(ctx, p)
		if err != nil {
			// One repository that cannot be listed does not stop the others.
			// The loop logs the error and handles what was listed.
			errs = append(errs, fmt.Errorf("%s: %w", p, err))
			continue
		}
		all = append(all, refs...)
	}
	return all, errors.Join(errs...)
}

func (w *watcher) Check(ctx context.Context, ref forge.ChangeRef) (guard.Due, error) {
	s := w.sessions[ref.Project]
	return guard.Check(ctx, s.forge, ref, s.op.ObserveMode(), runLog(s.op))
}

func (w *watcher) Run(ctx context.Context, ref forge.ChangeRef) (core.Outcome, error) {
	o := iterateOpts{hardenErr: w.hardenErr}
	if w.terminal != nil {
		o.terminal = events.Leveled{Sink: named{w.terminal, fmt.Sprintf("%s!%d: ", ref.Project, ref.IID)}, Max: events.Normal}
	}
	s := w.sessions[ref.Project]
	out, _, err := guard.RunIfDue(ctx, s.forge, ref, s.op.ObserveMode(), runLog(s.op), func(ctx context.Context) (core.Outcome, error) {
		return iterate(ctx, s, ref, o)
	})
	return out, err
}

// named puts the merge request in front of every message, so that the events
// of iterations running at the same time can be told apart.
type named struct {
	sink   events.Sink
	prefix string
}

func (n named) Emit(ev events.Event) {
	ev.Msg = n.prefix + ev.Msg
	n.sink.Emit(ev)
}

// anyMergeRequestURL turns the web address of a repository into the address
// of a merge request in it, which is what connect takes. The number is never
// used. kind is forge.type from the operator config; when it is empty, a host
// named github.* is GitHub and anything else is GitLab.
func anyMergeRequestURL(kind, repo string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(repo))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("%q is not a repository URL: need an http(s) address such as https://github.com/owner/repo", repo)
	}
	path := strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git")
	if strings.Contains(path, "/pull/") || strings.Contains(path, "/merge_requests/") {
		return "", fmt.Errorf("%q is a merge request, not a repository; use \"firehose run\" for one merge request", repo)
	}
	if strings.Count(path, "/") < 1 {
		return "", fmt.Errorf("%q is not a repository URL: no owner and repository in the path", repo)
	}
	if kind == "" {
		kind = "gitlab"
		if h := strings.ToLower(u.Hostname()); h == "github.com" || strings.HasPrefix(h, "github.") {
			kind = "github"
		}
	}
	base := u.Scheme + "://" + u.Host + "/" + path
	if kind == "github" {
		return base + "/pull/1", nil
	}
	return base + "/-/merge_requests/1", nil
}
