// Package watch is the loop behind "firehose watch": it polls for open merge
// requests and starts an iteration on each one that is due.
//
// Whether an iteration is due is decided from the log of finished runs
// (guard.Check), so a restarted watcher does not run everything again. The
// watcher itself only remembers what that log does not have: runs that failed
// and are waiting for a retry, and merge requests that firehose skipped.
package watch

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/kjulin/firehose/internal/core"
	"github.com/kjulin/firehose/internal/forge"
	"github.com/kjulin/firehose/internal/guard"
)

// Ops is what the loop needs done. It knows nothing about forges or agents.
type Ops interface {
	// List returns the open merge requests to look at. When it returns both
	// merge requests and an error, the list is incomplete: those it has are
	// still handled.
	List(ctx context.Context) ([]forge.ChangeRef, error)
	// Check says whether an iteration is due. It must be cheap.
	Check(ctx context.Context, ref forge.ChangeRef) (guard.Due, error)
	// Run performs one iteration, unless a last check says that none is due
	// any more; it then returns an Outcome without a Result.
	Run(ctx context.Context, ref forge.ChangeRef) (core.Outcome, error)
}

// Config sets the pace of the loop. Zero values get the defaults.
type Config struct {
	Interval    time.Duration // time between polls; default one minute
	Parallel    int           // iterations running at once; default 2
	MaxAttempts int           // failed runs on the same input before giving up; default 3
	Backoff     time.Duration // wait after the first failed run, quadrupled each time; default 2 minutes
	Once        bool          // poll once, wait for what was started, and return

	Log func(format string, args ...any) // one line per event; default: nothing

	now func() time.Time // for tests
}

// memo is what the watcher remembers about one merge request. It is only
// valid for the head and input it was made for.
type memo struct {
	head, input string
	skipped     bool      // firehose skipped it; a skip is not in the log of finished runs
	fails       int       // failed runs in a row
	next        time.Time // no retry before this
	gaveUp      bool      // the give-up line was logged
}

type loop struct {
	cfg Config
	ops Ops

	mu     sync.Mutex
	memos  map[forge.ChangeRef]*memo
	active map[forge.ChangeRef]bool
	slots  chan struct{}
	wg     sync.WaitGroup
	failed int // lists, checks and runs that failed; what Once reports
}

// Loop polls until ctx is cancelled, then waits for running iterations to
// stop and returns nil. With cfg.Once it returns after one poll and the
// iterations that poll started, with an error if listing, a check or a run
// failed.
func Loop(ctx context.Context, cfg Config, ops Ops) error {
	if cfg.Interval <= 0 {
		cfg.Interval = time.Minute
	}
	if cfg.Parallel <= 0 {
		cfg.Parallel = 2
	}
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = 3
	}
	if cfg.Backoff <= 0 {
		cfg.Backoff = 2 * time.Minute
	}
	if cfg.Log == nil {
		cfg.Log = func(string, ...any) {}
	}
	if cfg.now == nil {
		cfg.now = time.Now
	}
	l := &loop{cfg: cfg, ops: ops, memos: map[forge.ChangeRef]*memo{}, active: map[forge.ChangeRef]bool{}, slots: make(chan struct{}, cfg.Parallel)}
	defer l.wg.Wait()

	tick := time.NewTicker(cfg.Interval)
	defer tick.Stop()
	for {
		l.poll(ctx)
		if cfg.Once {
			// A cron job has only the exit code to go by.
			l.wg.Wait()
			l.mu.Lock()
			defer l.mu.Unlock()
			// What a stop caused was not counted, so what is counted failed
			// before it.
			if l.failed > 0 {
				return fmt.Errorf("watch: %d of the steps above failed", l.failed)
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

// poll looks at every open merge request once and starts what is due.
func (l *loop) poll(ctx context.Context) {
	refs, listErr := l.ops.List(ctx)
	if listErr != nil {
		if ctx.Err() == nil {
			l.cfg.Log("could not list merge requests: %v", listErr)
			l.fail()
		}
		if len(refs) == 0 {
			return
		}
	}
	open := map[forge.ChangeRef]bool{}
	for _, ref := range refs {
		open[ref] = true
		if ctx.Err() != nil {
			return
		}
		if l.busy(ref) {
			continue
		}
		due, err := l.ops.Check(ctx, ref)
		if err != nil {
			if ctx.Err() == nil {
				l.cfg.Log("%s: could not check: %v", name(ref), err)
				l.fail()
			}
			continue
		}
		if !due.Due || !l.admit(ref, due) {
			continue
		}
		// No free slot: leave it for the next poll rather than queue it, so
		// that it is checked again right before it runs.
		select {
		case l.slots <- struct{}{}:
		default:
			if !l.cfg.Once {
				continue
			}
			// There is no next poll: wait for a slot, then check again, as
			// the next poll would have.
			select {
			case l.slots <- struct{}{}:
			case <-ctx.Done():
				return
			}
			due, err = l.ops.Check(ctx, ref)
			if err != nil || !due.Due || !l.admit(ref, due) {
				<-l.slots
				if err != nil && ctx.Err() == nil {
					l.cfg.Log("%s: could not check: %v", name(ref), err)
					l.fail()
				}
				continue
			}
		}
		l.start(ctx, ref, due)
	}
	if listErr != nil {
		// A merge request that is missing from an incomplete list may well
		// be open.
		return
	}
	// Forget merge requests that are no longer open. One that is running is
	// kept until its run has ended.
	l.mu.Lock()
	for ref := range l.memos {
		if !open[ref] && !l.active[ref] {
			delete(l.memos, ref)
		}
	}
	l.mu.Unlock()
}

func (l *loop) fail() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.failed++
}

func (l *loop) busy(ref forge.ChangeRef) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.active[ref]
}

// admit applies what the watcher remembers to a merge request that is due.
func (l *loop) admit(ref forge.ChangeRef, due guard.Due) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	m := l.memos[ref]
	if m == nil || m.head != due.Head || m.input != due.Input {
		// Something a person controls changed: start from a clean slate.
		m = &memo{head: due.Head, input: due.Input}
		l.memos[ref] = m
	}
	switch {
	case m.skipped:
		return false
	case m.fails >= l.cfg.MaxAttempts:
		if !m.gaveUp {
			m.gaveUp = true
			l.cfg.Log("%s: %d runs failed; not trying again until the merge request changes", name(ref), m.fails)
		}
		return false
	case l.cfg.now().Before(m.next):
		return false
	}
	return true
}

func (l *loop) start(ctx context.Context, ref forge.ChangeRef, due guard.Due) {
	l.mu.Lock()
	l.active[ref] = true
	l.mu.Unlock()
	l.cfg.Log("%s: starting (%s)", name(ref), due.Why)
	l.wg.Add(1)
	go func() {
		defer l.wg.Done()
		defer func() { <-l.slots }()
		out, err := l.ops.Run(ctx, ref)

		l.mu.Lock()
		defer l.mu.Unlock()
		delete(l.active, ref)
		m := l.memos[ref]
		if m == nil || m.head != due.Head || m.input != due.Input {
			// The merge request changed meanwhile and the next poll decides.
			// The end of the run is logged all the same; what is remembered
			// about it is not kept.
			m = &memo{}
		}
		switch {
		case err != nil && ctx.Err() != nil:
			l.cfg.Log("%s: stopped", name(ref))
		case err != nil:
			m.fails++
			wait := l.cfg.Backoff << (2 * (m.fails - 1))
			m.next = l.cfg.now().Add(wait)
			l.cfg.Log("%s: run failed (%d of %d): %v", name(ref), m.fails, l.cfg.MaxAttempts, err)
			l.failed++
		case out.Result == "":
			l.cfg.Log("%s: not due any more", name(ref))
		default:
			m.fails, m.next = 0, time.Time{}
			// A skip is not in the log of finished runs.
			m.skipped = out.Result == core.Skipped
			line := string(out.Result)
			if out.Observe {
				line = "would be " + line
			}
			if out.Reason != "" {
				line += "  " + out.Reason
			}
			l.cfg.Log("%s: %s", name(ref), line)
		}
	}()
}

func name(ref forge.ChangeRef) string { return fmt.Sprintf("%s!%d", ref.Project, ref.IID) }
