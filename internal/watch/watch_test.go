package watch

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kjulin/firehose/internal/core"
	"github.com/kjulin/firehose/internal/forge"
	"github.com/kjulin/firehose/internal/guard"
)

// fakeOps is a set of merge requests. A run records itself and returns what
// the test scripted; by default it "handles" the merge request, after which
// Check no longer reports it as due, like a real finished iteration.
type fakeOps struct {
	mu       sync.Mutex
	open     []forge.ChangeRef
	due      map[forge.ChangeRef]guard.Due
	result   map[forge.ChangeRef]func(n int) (core.Outcome, error) // n counts the runs of that merge request from 1
	runs     map[forge.ChangeRef]int
	checks   int
	checked  map[forge.ChangeRef]int
	checkErr func(ref forge.ChangeRef, n int) error // n counts the checks of that merge request from 1
	listErr  error
	partial  bool // with listErr: the list is still returned, as the incomplete one it is
	running  int
	peak     int
	hold     chan struct{} // when set, every run waits for it
}

func mr(n int) forge.ChangeRef { return forge.ChangeRef{Project: "o/r", IID: n} }

func newOps(n int) *fakeOps {
	f := &fakeOps{due: map[forge.ChangeRef]guard.Due{}, result: map[forge.ChangeRef]func(int) (core.Outcome, error){}, runs: map[forge.ChangeRef]int{}}
	for i := 1; i <= n; i++ {
		f.open = append(f.open, mr(i))
		f.due[mr(i)] = guard.Due{Due: true, Why: "no run yet", Head: "h1", Input: "i1"}
	}
	return f
}

func (f *fakeOps) List(context.Context) ([]forge.ChangeRef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil && !f.partial {
		return nil, f.listErr
	}
	return append([]forge.ChangeRef(nil), f.open...), f.listErr
}

func (f *fakeOps) Check(_ context.Context, ref forge.ChangeRef) (guard.Due, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.checks++
	if f.checked == nil {
		f.checked = map[forge.ChangeRef]int{}
	}
	f.checked[ref]++
	if f.checkErr != nil {
		if err := f.checkErr(ref, f.checked[ref]); err != nil {
			return guard.Due{}, err
		}
	}
	return f.due[ref], nil
}

func (f *fakeOps) Run(ctx context.Context, ref forge.ChangeRef) (core.Outcome, error) {
	f.mu.Lock()
	f.runs[ref]++
	n := f.runs[ref]
	f.running++
	f.peak = max(f.peak, f.running)
	script, hold := f.result[ref], f.hold
	f.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.running--
	if ctx.Err() != nil {
		return core.Outcome{}, ctx.Err()
	}
	if script != nil {
		return script(n)
	}
	d := f.due[ref]
	d.Due = false
	f.due[ref] = d
	return core.Outcome{Result: core.Escalated, Reason: "needs a person"}, nil
}

func (f *fakeOps) ran(ref forge.ChangeRef) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.runs[ref]
}

func (f *fakeOps) set(ref forge.ChangeRef, d guard.Due) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.due[ref] = d
}

// harness drives polls by hand with a clock the test controls.
type harness struct {
	*loop
	ops  *fakeOps
	now  time.Time
	logs []string
	mu   sync.Mutex
}

func newHarness(ops *fakeOps, cfg Config) *harness {
	h := &harness{ops: ops, now: time.Unix(1_000_000, 0)}
	cfg.now = func() time.Time { h.mu.Lock(); defer h.mu.Unlock(); return h.now }
	cfg.Log = func(format string, args ...any) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.logs = append(h.logs, fmt.Sprintf(format, args...))
	}
	if cfg.Parallel == 0 {
		cfg.Parallel = 2
	}
	if cfg.MaxAttempts == 0 {
		cfg.MaxAttempts = 3
	}
	if cfg.Backoff == 0 {
		cfg.Backoff = 2 * time.Minute
	}
	h.loop = &loop{cfg: cfg, ops: ops, memos: map[forge.ChangeRef]*memo{}, active: map[forge.ChangeRef]bool{}, slots: make(chan struct{}, cfg.Parallel)}
	return h
}

// poll runs one poll and waits for the iterations it started.
func (h *harness) pollAndWait() {
	h.poll(context.Background())
	h.wg.Wait()
}

func (h *harness) advance(d time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.now = h.now.Add(d)
}

func (h *harness) logged(sub string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, l := range h.logs {
		if strings.Contains(l, sub) {
			n++
		}
	}
	return n
}

func TestRunsWhatIsDueAndOnlyOnce(t *testing.T) {
	ops := newOps(2)
	ops.set(mr(2), guard.Due{Why: "nothing changed", Head: "h1", Input: "i1"})
	h := newHarness(ops, Config{})
	for i := 0; i < 3; i++ {
		h.pollAndWait()
	}
	if ops.ran(mr(1)) != 1 || ops.ran(mr(2)) != 0 {
		t.Fatalf("runs: %v", ops.runs)
	}
	if h.logged("o/r!1: starting (no run yet)") != 1 || h.logged("o/r!1: ESCALATED  needs a person") != 1 {
		t.Errorf("log: %q", h.logs)
	}
	// The merge request changes: due again, once.
	ops.set(mr(1), guard.Due{Due: true, Why: "changed", Head: "h1", Input: "i2"})
	h.pollAndWait()
	h.pollAndWait()
	if ops.ran(mr(1)) != 2 {
		t.Fatalf("runs after a change: %d", ops.ran(mr(1)))
	}
}

// A skip leaves nothing on the merge request, so the check keeps saying
// "due". The watcher remembers the skip until the merge request changes.
func TestSkippedIsNotRunAgainUntilItChanges(t *testing.T) {
	ops := newOps(1)
	ops.result[mr(1)] = func(int) (core.Outcome, error) {
		return core.Outcome{Result: core.Skipped, Reason: "enabled_when is false"}, nil
	}
	h := newHarness(ops, Config{})
	for i := 0; i < 4; i++ {
		h.pollAndWait()
		h.advance(time.Hour)
	}
	if ops.ran(mr(1)) != 1 {
		t.Fatalf("runs: %d", ops.ran(mr(1)))
	}
	// Someone adds the label.
	ops.set(mr(1), guard.Due{Due: true, Why: "no run yet", Head: "h1", Input: "with-label"})
	h.pollAndWait()
	if ops.ran(mr(1)) != 2 {
		t.Fatalf("runs after the label: %d", ops.ran(mr(1)))
	}
}

func TestFailedRunsAreRetriedWithBackoffThenGivenUp(t *testing.T) {
	ops := newOps(1)
	ops.result[mr(1)] = func(int) (core.Outcome, error) { return core.Outcome{}, errors.New("boom") }
	h := newHarness(ops, Config{})

	h.pollAndWait() // first run fails; retry in 2 minutes
	h.pollAndWait()
	h.advance(119 * time.Second)
	h.pollAndWait()
	if n := ops.ran(mr(1)); n != 1 {
		t.Fatalf("retried before the backoff: %d runs", n)
	}
	h.advance(2 * time.Second)
	h.pollAndWait() // second run fails; retry in 8 minutes
	h.advance(7 * time.Minute)
	h.pollAndWait()
	if n := ops.ran(mr(1)); n != 2 {
		t.Fatalf("second backoff not kept: %d runs", n)
	}
	h.advance(2 * time.Minute)
	h.pollAndWait() // third run fails; that was the last attempt
	for i := 0; i < 3; i++ {
		h.advance(24 * time.Hour)
		h.pollAndWait()
	}
	if n := ops.ran(mr(1)); n != 3 {
		t.Fatalf("runs: %d, want 3", n)
	}
	if h.logged("run failed (3 of 3): boom") != 1 || h.logged("not trying again until the merge request changes") != 1 {
		t.Errorf("log: %q", h.logs)
	}

	// A change gives it a clean slate.
	ops.set(mr(1), guard.Due{Due: true, Why: "changed", Head: "h2", Input: "i1"})
	h.pollAndWait()
	if n := ops.ran(mr(1)); n != 4 {
		t.Fatalf("runs after a push: %d", n)
	}
}

// A run that succeeds after a failure clears the count.
func TestSuccessClearsFailures(t *testing.T) {
	ops := newOps(1)
	ops.result[mr(1)] = func(n int) (core.Outcome, error) {
		if n == 1 {
			return core.Outcome{}, errors.New("boom")
		}
		return core.Outcome{Result: core.Superseded}, nil // leaves it due, like a forge that lags
	}
	h := newHarness(ops, Config{})
	h.pollAndWait()
	h.advance(3 * time.Minute)
	for i := 0; i < 5; i++ {
		h.pollAndWait()
	}
	if n := ops.ran(mr(1)); n != 6 {
		t.Fatalf("runs: %d, want 6", n)
	}
}

func TestParallelLimitAndNoDoubleRun(t *testing.T) {
	ops := newOps(5)
	ops.hold = make(chan struct{})
	h := newHarness(ops, Config{Parallel: 2})
	h.poll(context.Background())
	h.poll(context.Background()) // the two running ones are not checked or started again
	// The runs start in their own goroutines; give them time to begin.
	running, started := 0, 0
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		ops.mu.Lock()
		running, started = ops.running, len(ops.runs)
		ops.mu.Unlock()
		if running == 2 {
			break
		}
	}
	if running != 2 || started != 2 {
		t.Fatalf("running %d, started %d; want 2 and 2", running, started)
	}
	close(ops.hold)
	h.wg.Wait()
	for i := 0; i < 3; i++ {
		h.pollAndWait()
	}
	ops.mu.Lock()
	defer ops.mu.Unlock()
	if ops.peak != 2 {
		t.Errorf("peak = %d", ops.peak)
	}
	for i := 1; i <= 5; i++ {
		if ops.runs[mr(i)] != 1 {
			t.Errorf("merge request %d ran %d times", i, ops.runs[mr(i)])
		}
	}
}

func TestClosedMergeRequestsAreForgotten(t *testing.T) {
	ops := newOps(1)
	ops.result[mr(1)] = func(int) (core.Outcome, error) { return core.Outcome{Result: core.Skipped}, nil }
	h := newHarness(ops, Config{})
	h.pollAndWait()
	ops.mu.Lock()
	ops.open = nil
	ops.mu.Unlock()
	h.pollAndWait()
	if len(h.memos) != 0 {
		t.Fatalf("memos: %v", h.memos)
	}
}

func TestListErrorIsLoggedAndTheLoopGoesOn(t *testing.T) {
	ops := newOps(1)
	ops.listErr = errors.New("forge is down")
	h := newHarness(ops, Config{})
	h.pollAndWait()
	if ops.ran(mr(1)) != 0 || h.logged("could not list merge requests: forge is down") != 1 {
		t.Fatalf("runs %d, log %q", ops.ran(mr(1)), h.logs)
	}
	ops.mu.Lock()
	ops.listErr = nil
	ops.mu.Unlock()
	h.pollAndWait()
	if ops.ran(mr(1)) != 1 {
		t.Fatal("did not recover")
	}
}

// A list that is incomplete is logged, what it has is handled, and nothing
// is forgotten: a merge request that is missing from it may well be open.
func TestIncompleteListForgetsNothing(t *testing.T) {
	ops := newOps(2)
	skip := func(int) (core.Outcome, error) { return core.Outcome{Result: core.Skipped}, nil }
	ops.result[mr(1)], ops.result[mr(2)] = skip, skip
	h := newHarness(ops, Config{})
	h.pollAndWait()
	// The repository of the first one cannot be listed for a while.
	ops.mu.Lock()
	ops.open, ops.listErr, ops.partial = []forge.ChangeRef{mr(2)}, errors.New("o/q: 502"), true
	ops.mu.Unlock()
	h.pollAndWait()
	if h.logged("could not list merge requests: o/q: 502") != 1 {
		t.Errorf("log: %q", h.logs)
	}
	ops.mu.Lock()
	ops.open, ops.listErr = []forge.ChangeRef{mr(1), mr(2)}, nil
	ops.mu.Unlock()
	h.pollAndWait()
	if ops.ran(mr(1)) != 1 || ops.ran(mr(2)) != 1 {
		t.Fatalf("a skipped merge request ran again: %v", ops.runs)
	}
	// What an incomplete list does have is handled.
	ops.set(mr(2), guard.Due{Due: true, Why: "no run yet", Head: "h1", Input: "with-label"})
	ops.mu.Lock()
	ops.open, ops.listErr = []forge.ChangeRef{mr(2)}, errors.New("o/q: 502")
	ops.mu.Unlock()
	h.pollAndWait()
	if ops.ran(mr(2)) != 2 {
		t.Fatalf("runs: %v", ops.runs)
	}
}

// A merge request that is merged or closed while its iteration runs is gone
// from the list before the run returns. The end of the run is still logged,
// and a failure still counted.
func TestEndIsLoggedWhenTheMergeRequestClosedMeanwhile(t *testing.T) {
	ops := newOps(2)
	ops.hold = make(chan struct{})
	ops.result[mr(1)] = func(int) (core.Outcome, error) { return core.Outcome{Result: core.Merged}, nil }
	ops.result[mr(2)] = func(int) (core.Outcome, error) { return core.Outcome{}, errors.New("boom") }
	h := newHarness(ops, Config{})
	h.poll(context.Background())
	ops.mu.Lock()
	ops.open = nil
	ops.mu.Unlock()
	h.poll(context.Background())
	close(ops.hold)
	h.wg.Wait()
	if h.logged("o/r!1: MERGED") != 1 || h.logged("o/r!2: run failed (1 of 3): boom") != 1 {
		t.Fatalf("log: %q", h.logs)
	}
	// Once the runs have ended, the next poll forgets both.
	h.pollAndWait()
	if len(h.memos) != 0 {
		t.Fatalf("memos: %v", h.memos)
	}
}

// With Once there is no next poll to leave a merge request to: every one
// that is due runs, within the parallel limit.
func TestOnceRunsEverythingThatIsDue(t *testing.T) {
	ops := newOps(7)
	// The first ones are skipped by firehose, which leaves them due.
	skip := func(int) (core.Outcome, error) { return core.Outcome{Result: core.Skipped}, nil }
	ops.result[mr(1)], ops.result[mr(2)], ops.result[mr(3)] = skip, skip, skip
	if err := Loop(context.Background(), Config{Once: true, Parallel: 2}, ops); err != nil {
		t.Fatal(err)
	}
	ops.mu.Lock()
	defer ops.mu.Unlock()
	for i := 1; i <= 7; i++ {
		if ops.runs[mr(i)] != 1 {
			t.Errorf("merge request %d ran %d times", i, ops.runs[mr(i)])
		}
	}
	if ops.peak > 2 {
		t.Errorf("peak = %d", ops.peak)
	}
}

// Waiting for a slot with Once ends when the watcher is stopped.
func TestOnceStopsWhileWaitingForASlot(t *testing.T) {
	ops := newOps(3)
	ops.hold = make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Loop(ctx, Config{Once: true, Parallel: 1}, ops) }()
	for ops.ran(mr(1)) == 0 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("loop did not stop")
	}
	if n := ops.ran(mr(2)) + ops.ran(mr(3)); n != 0 {
		t.Fatalf("%d runs started after the stop", n)
	}
}

func TestLoopOnceAndCancel(t *testing.T) {
	ops := newOps(2)
	if err := Loop(context.Background(), Config{Once: true}, ops); err != nil {
		t.Fatal(err)
	}
	if ops.ran(mr(1)) != 1 || ops.ran(mr(2)) != 1 {
		t.Fatalf("once: runs %v", ops.runs)
	}

	// Cancelling stops the loop and the iteration that is running.
	ops = newOps(1)
	ops.hold = make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	var mu sync.Mutex
	var logs []string
	go func() {
		done <- Loop(ctx, Config{Interval: time.Millisecond, Log: func(f string, a ...any) {
			mu.Lock()
			defer mu.Unlock()
			logs = append(logs, fmt.Sprintf(f, a...))
		}}, ops)
	}()
	for ops.ran(mr(1)) == 0 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("loop did not stop")
	}
	mu.Lock()
	defer mu.Unlock()
	if got := strings.Join(logs, "\n"); !strings.Contains(got, "o/r!1: stopped") || strings.Contains(got, "run failed") {
		t.Errorf("log:\n%s", got)
	}
}

// A cron job has only the exit code to go by: with Once, a failed list,
// check or run is an error. The long-running loop logs and goes on.
func TestOnceReportsFailures(t *testing.T) {
	// Nothing failed, whatever the results were.
	ops := newOps(2)
	ops.result[mr(2)] = func(int) (core.Outcome, error) { return core.Outcome{Result: core.Skipped}, nil }
	if err := Loop(context.Background(), Config{Once: true}, ops); err != nil {
		t.Fatalf("no failure: %v", err)
	}

	// A failed run; the other merge request is still handled.
	ops = newOps(2)
	ops.result[mr(1)] = func(int) (core.Outcome, error) { return core.Outcome{}, errors.New("boom") }
	err := Loop(context.Background(), Config{Once: true}, ops)
	if err == nil || !strings.Contains(err.Error(), "1 of the steps above failed") {
		t.Fatalf("failed run: err = %v", err)
	}
	if ops.ran(mr(2)) != 1 {
		t.Fatal("the other merge request was not handled")
	}

	// A failed list.
	ops = newOps(1)
	ops.listErr = errors.New("forge is down")
	if err := Loop(context.Background(), Config{Once: true}, ops); err == nil {
		t.Fatal("failed list: expected an error")
	}

	// A failed check; the other merge request is still handled.
	ops = newOps(2)
	ops.checkErr = func(ref forge.ChangeRef, _ int) error {
		if ref == mr(1) {
			return errors.New("boom")
		}
		return nil
	}
	err = Loop(context.Background(), Config{Once: true}, ops)
	if err == nil || !strings.Contains(err.Error(), "1 of the steps above failed") {
		t.Fatalf("failed check: err = %v", err)
	}
	if ops.ran(mr(1)) != 0 || ops.ran(mr(2)) != 1 {
		t.Fatalf("failed check: runs = %d, %d", ops.ran(mr(1)), ops.ran(mr(2)))
	}

	// A check that fails when it is repeated after the wait for a slot.
	ops = newOps(2)
	ops.checkErr = func(ref forge.ChangeRef, n int) error {
		if ref == mr(2) && n == 2 {
			return errors.New("boom")
		}
		return nil
	}
	err = Loop(context.Background(), Config{Once: true, Parallel: 1}, ops)
	if err == nil || !strings.Contains(err.Error(), "1 of the steps above failed") {
		t.Fatalf("failed second check: err = %v", err)
	}
	if ops.ran(mr(1)) != 1 || ops.ran(mr(2)) != 0 {
		t.Fatalf("failed second check: runs = %d, %d", ops.ran(mr(1)), ops.ran(mr(2)))
	}

	// Being stopped is not a failure.
	ops = newOps(1)
	ops.hold = make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Loop(ctx, Config{Once: true}, ops) }()
	for ops.ran(mr(1)) == 0 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("stopped: %v", err)
	}

	// A step that failed before the stop is still reported.
	ops = newOps(1)
	ops.listErr, ops.partial = errors.New("forge is down"), true
	ops.hold = make(chan struct{})
	ctx, cancel = context.WithCancel(context.Background())
	go func() { done <- Loop(ctx, Config{Once: true}, ops) }()
	for ops.ran(mr(1)) == 0 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-done; err == nil || !strings.Contains(err.Error(), "1 of the steps above failed") {
		t.Fatalf("stopped after a failed list: err = %v", err)
	}
}
