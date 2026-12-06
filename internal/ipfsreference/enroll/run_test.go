package enroll

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeLock is a held (or not held) single-enroller lock.
type fakeLock struct {
	mu    sync.Mutex
	ok    bool
	held  bool // what ConfirmHeld answers
	since time.Time
	lost  chan struct{}
}

func newFakeLock(ok bool) *fakeLock {
	return &fakeLock{ok: ok, held: ok, since: time.Now().Add(-time.Hour), lost: make(chan struct{})}
}

func (f *fakeLock) Tenure() (<-chan struct{}, time.Time, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lost, f.since, f.ok
}

func (f *fakeLock) ConfirmHeld(context.Context) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.held, nil
}

// loopRig records what the loop called, in order.
type loopRig struct {
	mu    sync.Mutex
	calls []string
	sets  []Settings
}

func (r *loopRig) note(s string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, s)
}

func (r *loopRig) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.calls...)
}

func (r *loopRig) count(s string) int {
	n := 0
	for _, c := range r.snapshot() {
		if c == s {
			n++
		}
	}
	return n
}

func (r *loopRig) loop(lock Lock, holdback *int64) *Loop {
	n := 0
	return &Loop{
		Interval: 5 * time.Millisecond, PassTimeout: time.Minute, Lock: lock,
		Settings: func() Settings { return Settings{HoldbackDays: *holdback} },
		Pass: func(_ context.Context, set Settings) (Report, error) {
			r.mu.Lock()
			r.sets = append(r.sets, set)
			r.mu.Unlock()
			n++
			r.note("pass")
			if n == 1 {
				return Report{}, errors.New("bucket down") // must not end the loop
			}
			return Report{Pinned: 1}, nil
		},
		Withdraw: func(context.Context, int64) error { r.note("withdraw"); return errors.New("node down") },
		Beat:     func(context.Context) error { r.note("beat"); return nil },
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func runUntil(t *testing.T, l *Loop, done func() bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { l.Run(ctx); close(stopped) }()
	deadline := time.Now().Add(5 * time.Second)
	for !done() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("the loop did not stop on cancel")
	}
	if !done() {
		t.Fatal("the condition never held")
	}
}

func TestLoopSurvivesAFailingPassAndCallsTheHooks(t *testing.T) {
	rig := &loopRig{}
	holdback := int64(7)
	l := rig.loop(newFakeLock(true), &holdback)
	inner := l.Pass
	l.Pass = func(ctx context.Context, set Settings) (Report, error) {
		holdback = 3 // an admin change between passes reaches the next one
		return inner(ctx, set)
	}
	runUntil(t, l, func() bool { return len(rig.snapshot()) >= 6 })
	got := rig.snapshot()
	// The withdrawal runs first: an enrolment pass that uses up the timeout must
	// not starve it, and a failed withdrawal does not stop enrolment.
	for i, w := range []string{"withdraw", "pass", "beat", "withdraw", "pass", "beat"} {
		if got[i] != w {
			t.Fatalf("calls = %v", got)
		}
	}
	if rig.sets[0].HoldbackDays != 7 || rig.sets[1].HoldbackDays != 3 {
		t.Fatalf("settings per pass = %+v; each pass must read them afresh", rig.sets)
	}
}

func TestLoopWithoutTheLockRunsNoPass(t *testing.T) {
	for name, lock := range map[string]*fakeLock{
		"not leader":                newFakeLock(false),
		"leader by flag, not by db": {ok: true, held: false, lost: make(chan struct{})},
		"lock just acquired":        {ok: true, held: true, since: time.Now().Add(time.Hour), lost: make(chan struct{})},
	} {
		rig := &loopRig{}
		holdback := int64(7)
		l := rig.loop(lock, &holdback)
		l.Settle = 2 * time.Hour
		runUntil(t, l, func() bool { return rig.count("beat") >= 3 })
		if rig.count("pass")+rig.count("withdraw") != 0 {
			t.Errorf("%s: calls = %v; no pass may run", name, rig.snapshot())
		}
	}
}

func TestLoopToleratesNilHooks(t *testing.T) {
	rig := &loopRig{}
	holdback := int64(7)
	l := rig.loop(newFakeLock(true), &holdback)
	l.Withdraw, l.Beat = nil, nil
	runUntil(t, l, func() bool { return len(rig.snapshot()) >= 2 })
}

// blockingPass blocks until its context ends and records why.
func blockingPass(rig *loopRig) func(context.Context, Settings) (Report, error) {
	return func(ctx context.Context, _ Settings) (Report, error) {
		rig.note("pass")
		<-ctx.Done()
		rig.note(context.Cause(ctx).Error())
		return Report{}, ctx.Err()
	}
}

func TestLoopTimesOutAStalledPass(t *testing.T) {
	rig := &loopRig{}
	holdback := int64(7)
	l := rig.loop(newFakeLock(true), &holdback)
	l.PassTimeout = 20 * time.Millisecond
	l.Pass = blockingPass(rig)
	runUntil(t, l, func() bool { return rig.count("pass") >= 2 })
	if rig.count(context.DeadlineExceeded.Error()) == 0 {
		t.Fatalf("calls = %v; the first pass must end by its timeout", rig.snapshot())
	}
}

func TestLoopCancelsThePassWhenTheLockIsLost(t *testing.T) {
	rig := &loopRig{}
	holdback := int64(7)
	lock := newFakeLock(true)
	l := rig.loop(lock, &holdback)
	l.Pass = blockingPass(rig)
	runUntil(t, l, func() bool {
		if rig.count("pass") == 1 {
			lock.mu.Lock()
			if lock.ok {
				lock.ok, lock.held = false, false
				close(lock.lost)
			}
			lock.mu.Unlock()
		}
		return rig.count(errLockLost.Error()) == 1 && rig.count("beat") >= 2
	})
	if rig.count("pass") != 1 {
		t.Fatalf("calls = %v; no pass may start after the lock is lost", rig.snapshot())
	}
}

// A pass that ignores its context hangs the loop; the loop must then stop
// reporting itself healthy, so the poller-tick heartbeat stops too.
func TestLoopReportsAHungPassUnhealthy(t *testing.T) {
	rig := &loopRig{}
	holdback := int64(7)
	l := rig.loop(newFakeLock(true), &holdback)
	l.PassTimeout = 10 * time.Millisecond
	release := make(chan struct{})
	l.Pass = func(context.Context, Settings) (Report, error) { rig.note("pass"); <-release; return Report{}, nil }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go l.Run(ctx)
	for rig.count("pass") == 0 {
		time.Sleep(time.Millisecond)
	}
	if !l.Healthy(time.Now()) {
		t.Fatal("unhealthy at the start of a pass")
	}
	time.Sleep(50 * time.Millisecond)
	if l.Healthy(time.Now()) {
		t.Fatal("still healthy with a pass hung past its timeout plus an interval")
	}
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for !l.Healthy(time.Now()) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !l.Healthy(time.Now()) {
		t.Fatal("not healthy again after the pass returned")
	}
}

func TestLoopCancelsTheWithdrawalWhenTheLockIsLost(t *testing.T) {
	rig := &loopRig{}
	holdback := int64(7)
	lock := newFakeLock(true)
	l := rig.loop(lock, &holdback)
	l.Pass = func(context.Context, Settings) (Report, error) { rig.note("pass"); return Report{}, nil }
	l.Withdraw = func(ctx context.Context, _ int64) error {
		rig.note("withdraw")
		<-ctx.Done()
		rig.note(context.Cause(ctx).Error())
		return ctx.Err()
	}
	runUntil(t, l, func() bool {
		if rig.count("withdraw") == 1 {
			lock.mu.Lock()
			if lock.ok {
				lock.ok, lock.held = false, false
				close(lock.lost)
			}
			lock.mu.Unlock()
		}
		return rig.count(errLockLost.Error()) == 1
	})
}

// A tenure can end and be re-acquired between Tenure and ConfirmHeld; the
// re-acquired lock answers "held", but the pass would run under the old
// tenure's channel. It must not run.
func TestLoopSkipsThePassWhenTheTenureEndedBeforeIt(t *testing.T) {
	rig := &loopRig{}
	holdback := int64(7)
	l := rig.loop(&confirmEndsTenure{fakeLock: newFakeLock(true)}, &holdback)
	runUntil(t, l, func() bool { return rig.count("beat") >= 3 })
	if rig.count("pass") != 0 {
		t.Fatalf("calls = %v; no pass may run on an ended tenure", rig.snapshot())
	}
}

// confirmEndsTenure ends the tenure it handed out, then answers "held" (as a
// re-acquired lock would), on every ConfirmHeld.
type confirmEndsTenure struct{ *fakeLock }

func (c *confirmEndsTenure) ConfirmHeld(context.Context) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	close(c.lost)
	c.lost = make(chan struct{})
	return true, nil
}

// The sweep removes blocks an add stored with pin=false, so it never runs
// while an add is in flight (LockKey), and it carries the tenure's epoch.
func TestLoopNeverInterleavesTheSweepWithAnAdd(t *testing.T) {
	rig, holdback := &loopRig{}, int64(7)
	l := rig.loop(newFakeLock(true), &holdback)
	var inFlight atomic.Int32
	var bad atomic.Bool
	busy := func(name string) {
		bad.CompareAndSwap(false, inFlight.Add(1) != 1)
		time.Sleep(time.Millisecond)
		inFlight.Add(-1)
		rig.note(name)
	}
	l.Fence = func(context.Context) (int64, error) { return 7, nil }
	l.Pass = func(context.Context, Settings) (Report, error) { busy("pass"); return Report{}, nil }
	l.Withdraw = func(_ context.Context, epoch int64) error {
		bad.CompareAndSwap(false, epoch != 7)
		busy("withdraw")
		return nil
	}
	runUntil(t, l, func() bool { return rig.count("pass") >= 5 })
	if bad.Load() {
		t.Fatalf("the sweep ran beside a pass, or without the tenure's epoch: %v", rig.snapshot())
	}
}

// A sweep that found the lock lost ends the iteration: no pass runs.
func TestLoopRunsNoPassWhenTheSweepLostTheLock(t *testing.T) {
	rig, holdback := &loopRig{}, int64(7)
	l := rig.loop(newFakeLock(true), &holdback)
	l.Withdraw = func(context.Context, int64) error { rig.note("withdraw"); return errors.Join(errLockLost, nil) }
	runUntil(t, l, func() bool { return rig.count("withdraw") >= 2 })
	if rig.count("pass") != 0 {
		t.Fatalf("calls = %v", rig.snapshot())
	}
}

// A stalled sweep leaves the pass time; a stalled pass does not stop the next sweep.
func TestLoopStarvesNeitherTheSweepNorThePass(t *testing.T) {
	rig, holdback := &loopRig{}, int64(7)
	l := rig.loop(newFakeLock(true), &holdback)
	l.PassTimeout = 300 * time.Millisecond
	l.Withdraw = func(ctx context.Context, _ int64) error { rig.note("withdraw"); <-ctx.Done(); return ctx.Err() }
	var left []time.Duration
	l.Pass = func(ctx context.Context, _ Settings) (Report, error) {
		d, _ := ctx.Deadline()
		left = append(left, time.Until(d))
		rig.note("pass")
		<-ctx.Done()
		return Report{}, ctx.Err()
	}
	runUntil(t, l, func() bool { return rig.count("pass") >= 2 })
	if left[0] < 150*time.Millisecond || rig.count("withdraw") < 2 {
		t.Fatalf("the pass had %v of 300ms after a stalled sweep; calls %v", left[0], rig.snapshot())
	}
}

// A sweep cut by its deadline may leave a block removal running on the node,
// and the pass adds with pin=false: it waits Settle first, then still runs.
func TestLoopSettlesAfterATimedOutSweep(t *testing.T) {
	rig, holdback := &loopRig{}, int64(7)
	l := rig.loop(newFakeLock(true), &holdback)
	l.PassTimeout, l.Settle = 300*time.Millisecond, 60*time.Millisecond
	var ended time.Time
	var gap []time.Duration
	l.Withdraw = func(ctx context.Context, _ int64) error { <-ctx.Done(); ended = time.Now(); return ctx.Err() }
	l.Pass = func(context.Context, Settings) (Report, error) {
		gap = append(gap, time.Since(ended))
		rig.note("pass")
		return Report{}, nil
	}
	runUntil(t, l, func() bool { return rig.count("pass") >= 1 })
	if gap[0] < 60*time.Millisecond {
		t.Fatalf("the pass started %v after a timed-out sweep; want at least Settle", gap[0])
	}
}
