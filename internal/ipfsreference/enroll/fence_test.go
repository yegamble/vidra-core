package enroll

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Another holder bumps the epoch during the add: every later write of this
// pass is fenced, so it ends with ErrFenced and records no root, no failure
// and no budget, rather than a per-video refusal in the ledger.
func TestPassEndsOnTheFenceAndRecordsNothing(t *testing.T) {
	r := newRig(t)
	r.l.epoch, r.set.Epoch = 4, 4
	v := uuid.New()
	r.video(v)
	r.n.onAdd = func() { r.l.mu.Lock(); r.l.epoch++; r.l.mu.Unlock() }
	if _, err := r.e.Pass(context.Background(), r.set); !errors.Is(err, ErrFenced) {
		t.Fatalf("Pass = %v, want ErrFenced", err)
	}
	if p := r.l.pin(v); p.State != "enrolling" || p.RootCid != nil || p.LastErrorCode != "" {
		t.Fatalf("row = %+v; a fenced pass must change nothing after the bump", p)
	}
	if len(r.l.budget) != 0 || len(r.n.pinned) != 0 {
		t.Fatalf("budget %v, pinned %v", r.l.budget, r.n.pinned)
	}
}

// A stale holder's insert matches no row, exactly like a live row appearing;
// it must read as the fence, not as a skipped candidate.
func TestPassTellsAFencedInsertFromALiveRow(t *testing.T) {
	r := newRig(t)
	r.l.epoch, r.set.Epoch = 2, 1
	v := uuid.New()
	r.video(v)
	if _, err := r.e.Pass(context.Background(), r.set); !errors.Is(err, ErrFenced) {
		t.Fatalf("Pass = %v, want ErrFenced", err)
	}
	if len(r.l.pins) != 0 {
		t.Fatalf("pins = %v", r.l.pins)
	}
}

// The loop takes an epoch once per tenure, before that tenure's first pass,
// and every pass of the tenure carries it. A failed bump runs no pass.
func TestLoopFencesOncePerTenure(t *testing.T) {
	lock := newFakeLock(true)
	var bumps int64
	bumpErr := errors.New("db down")
	var got []int64
	l := &Loop{Interval: time.Millisecond, PassTimeout: time.Minute, Lock: lock,
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Settings: func() Settings { return Settings{} },
		Fence: func(context.Context) (int64, error) {
			if bumpErr != nil {
				err := bumpErr
				bumpErr = nil
				return 0, err
			}
			bumps++
			return bumps * 10, nil
		},
		Pass: func(_ context.Context, s Settings) (Report, error) { got = append(got, s.Epoch); return Report{}, nil }}
	ctx := context.Background()
	l.once(ctx) // the bump fails: no pass
	l.once(ctx)
	l.once(ctx)
	lock.mu.Lock()
	lock.since, lock.lost = time.Now().Add(-time.Minute), make(chan struct{}) // a new tenure
	lock.mu.Unlock()
	l.once(ctx)
	if !slices.Equal(got, []int64{10, 10, 20}) || bumps != 2 {
		t.Fatalf("epochs per pass = %v after %d bumps, want [10 10 20] after 2", got, bumps)
	}
}

// A fenced pass ends the iteration: the withdrawal pass does not run.
func TestLoopRunsNoWithdrawalAfterAFencedPass(t *testing.T) {
	rig := &loopRig{}
	holdback := int64(7)
	l := rig.loop(newFakeLock(true), &holdback)
	l.Pass = func(context.Context, Settings) (Report, error) { rig.note("pass"); return Report{}, ErrFenced }
	runUntil(t, l, func() bool { return rig.count("pass") >= 2 })
	if rig.count("withdraw") != 0 {
		t.Fatalf("calls = %v; no withdrawal may follow a fenced pass", rig.snapshot())
	}
}
