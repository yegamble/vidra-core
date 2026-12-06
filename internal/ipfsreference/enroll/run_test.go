package enroll

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"
)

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

func (r *loopRig) loop(locked bool, holdback *int64) Loop {
	n := 0
	return Loop{
		Interval: 5 * time.Millisecond,
		Locked:   func() bool { return locked },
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
		Withdraw: func(context.Context) error { r.note("withdraw"); return errors.New("node down") },
		Beat:     func(context.Context) error { r.note("beat"); return nil },
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func runUntil(t *testing.T, l Loop, done func() bool) {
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
}

func TestLoopSurvivesAFailingPassAndCallsTheHooks(t *testing.T) {
	r := &loopRig{}
	holdback := int64(7)
	l := r.loop(true, &holdback)
	inner := l.Pass
	l.Pass = func(ctx context.Context, set Settings) (Report, error) {
		holdback = 3 // an admin change between passes reaches the next one
		return inner(ctx, set)
	}
	runUntil(t, l, func() bool { return len(r.snapshot()) >= 6 })
	got := r.snapshot()
	want := []string{"pass", "withdraw", "beat", "pass", "withdraw", "beat"}
	for i, w := range want {
		if got[i] != w {
			t.Fatalf("calls = %v, want a prefix of %v", got, want)
		}
	}
	if r.sets[0].HoldbackDays != 7 || r.sets[1].HoldbackDays != 3 {
		t.Fatalf("settings per pass = %+v; each pass must read them afresh", r.sets)
	}
}

func TestLoopWithoutTheLockRunsNoPass(t *testing.T) {
	r := &loopRig{}
	holdback := int64(7)
	l := r.loop(false, &holdback)
	beats := func() int {
		n := 0
		for _, c := range r.snapshot() {
			if c == "beat" {
				n++
			}
		}
		return n
	}
	runUntil(t, l, func() bool { return beats() >= 3 })
	for _, c := range r.snapshot() {
		if c != "beat" {
			t.Fatalf("a process without the lock called %s; calls = %v", c, r.snapshot())
		}
	}
}

func TestLoopToleratesNilHooks(t *testing.T) {
	r := &loopRig{}
	holdback := int64(7)
	l := r.loop(true, &holdback)
	l.Withdraw, l.Beat = nil, nil
	runUntil(t, l, func() bool { return len(r.snapshot()) >= 2 })
}
