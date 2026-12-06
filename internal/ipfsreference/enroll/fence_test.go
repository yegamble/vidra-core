package enroll

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// Another holder bumps the epoch during the add: every later ledger write of
// this pass is fenced, so it ends with ErrFenced (naming the root the add left
// unrecorded) and records no root and no failure. The bytes it read are still
// charged: the budget is not fenced.
func TestPassEndsOnTheFenceAndRecordsNothing(t *testing.T) {
	r := newRig(t)
	r.l.epoch, r.set.Epoch = 4, 4
	v := uuid.New()
	r.video(v)
	r.n.onAdd = func() { r.l.mu.Lock(); r.l.epoch++; r.l.mu.Unlock() }
	_, err := r.e.Pass(context.Background(), r.set)
	if !errors.Is(err, ErrFenced) || !strings.Contains(err.Error(), "bafyroot") {
		t.Fatalf("Pass = %v, want ErrFenced naming the unrecorded root", err)
	}
	if p := r.l.pin(v); p.State != "enrolling" || p.RootCid != nil || p.LastErrorCode != "" {
		t.Fatalf("row = %+v; a fenced pass must change nothing after the bump", p)
	}
	if r.l.budget["enrolment"] == 0 || len(r.n.pinned) != 0 {
		t.Fatalf("budget %v, pinned %v; the read bytes must be charged and nothing pinned", r.l.budget, r.n.pinned)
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

// A fenced withdrawal ends the iteration: no enrolment pass runs on the stale
// epoch, and the next iteration takes a new one before withdrawing again.
func TestLoopRunsNoPassAfterAFencedWithdrawal(t *testing.T) {
	rig := &loopRig{}
	holdback := int64(7)
	l := rig.loop(newFakeLock(true), &holdback)
	var bumps int64
	l.Fence = func(context.Context) (int64, error) { bumps++; return bumps, nil }
	var got []int64
	l.Withdraw = func(_ context.Context, epoch int64) error {
		rig.note("withdraw")
		got = append(got, epoch)
		return ErrFenced
	}
	runUntil(t, l, func() bool { return rig.count("withdraw") >= 2 })
	if rig.count("pass") != 0 || got[0] != 1 || got[1] != 2 {
		t.Fatalf("calls = %v, epochs %v; no pass may follow a fenced withdrawal, and each retry re-fences", rig.snapshot(), got)
	}
}

// A fenced pass forgets its epoch: the next iteration confirms the lock and
// takes a new one (a stale holder's late bump must not fence the real holder
// for its whole tenure). Each bump runs under a deadline.
func TestLoopRebumpsAfterAFencedPass(t *testing.T) {
	var bumps int64
	var got []int64
	l := &Loop{Interval: time.Millisecond, PassTimeout: time.Minute, Lock: newFakeLock(true),
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Settings: func() Settings { return Settings{} },
		Fence: func(ctx context.Context) (int64, error) {
			if _, ok := ctx.Deadline(); !ok {
				t.Error("the bump runs without a deadline")
			}
			bumps++
			return bumps * 10, nil
		},
		Pass: func(_ context.Context, s Settings) (Report, error) {
			got = append(got, s.Epoch)
			if len(got) == 1 {
				return Report{}, ErrFenced
			}
			return Report{}, nil
		}}
	l.once(context.Background())
	l.once(context.Background())
	l.once(context.Background())
	if !slices.Equal(got, []int64{10, 20, 20}) || bumps != 2 {
		t.Fatalf("epochs per pass = %v after %d bumps, want [10 20 20] after 2", got, bumps)
	}
}

// The sweep carries the epoch too: a fenced state change ends it with
// ErrFenced instead of reading as a stale view.
func TestSweepEndsOnTheFence(t *testing.T) {
	r := newSweepRig(t)
	v := uuid.New()
	r.l.pins[1] = &sqlcgen.IpfsReferencePin{ID: 1, VideoID: v, MasterKey: dir(v, 1) + "master.m3u8", State: "pinned"}
	r.l.epoch = 3
	if _, err := r.s.Pass(context.Background(), 2, 100); !errors.Is(err, ErrFenced) {
		t.Fatalf("sweep = %v, want ErrFenced", err)
	}
	if r.state(v) != "pinned" {
		t.Fatalf("state = %s", r.state(v))
	}
}
