package enroll

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/vidra/vidra-core/internal/ipfsreference/kubo"
)

// LockKey is the single-enroller lock's object id in leaderlock's
// SingletonCronClass (key 1 is the singleton crons). The ipfs-reference-enroll
// subcommand holds it as a session-level advisory lock for the life of the
// process.
//
// Pass depends on it: it reads every row still `enrolling` at its start as the
// leftover of an interrupted pass and fails or withdraws it. A second enroller
// running at the same time would do that to rows the first is still adding, so
// a process that does not hold the lock never runs a pass.
//
// The lock narrows that window; the epoch (0206) fences the ledger. Pass writes
// through the pool, not the lock's session, so a pass whose session has just
// died keeps running until the loop notices (Lock's tenure ends, or ConfirmHeld
// at the next pass) and cancels it; a new holder waits Settle, then takes the
// next epoch (Loop.Fence) before its first pass. From that bump on, every Pass
// write to ipfs_reference_pins and ipfs_reference_objects is refused for the old
// holder in the same statement (ErrFenced ends its pass); a write already in
// flight finishes first, as the bump waits for it.
//
// What the epoch does NOT fence: anything on the node. A stale holder's add,
// PinAdd, unpin or block removal still reaches the node until its pass is
// cancelled, its reads are unfenced, and so is its enrolment budget charge (the
// bytes were read; refusing the charge would undercount the cap). The bump
// itself runs on the lock's own session and only while it holds the lock, so a
// holder whose session died cannot bump over its successor.
//
// Sweeper.Pass re-confirms the lock and the epoch before each unpin and each
// block/rm batch (Sweeper.guard), so a deposed sweep stops at its next check.
// The one call already past the check has no duration bound: the client has no
// timeout of its own, and cancelling the pass only drops the connection, not
// work the node has started. That is accepted because the call was issued
// while this process held the lock and the epoch, and it only removes the pin
// or blocks of a row already withdrawing, which the next holder would remove
// too; the one hazard, removing a block a successor's add has just stored, is
// narrowed (not closed) by Settle, which the successor waits before any add.
const LockKey int32 = 2

// Lock is the single-enroller lock (*leaderlock.Elector).
type Lock interface {
	// Tenure reports whether this process leads, since when, and a channel
	// closed when that ends.
	Tenure() (lost <-chan struct{}, since time.Time, ok bool)
	// ConfirmHeld asks the database, on the lock's own session.
	ConfirmHeld(ctx context.Context) (bool, error)
}

// withdrawShare: the withdrawal pass may use at most 1/withdrawShare of
// PassTimeout.
const withdrawShare = 3

var errLockLost = errors.New("ipfs-reference-enroll: the single-enroller lock was lost")

// Dial builds an Enroller on the reference node's RPC, reading the add-capable
// token from tokenFile. Only this package may import the node client
// (kubo/boundary_test.go), so the subcommand builds it here.
func Dial(l Ledger, s Storage, rpcURL, tokenFile string) (*Enroller, error) {
	n, err := kubo.New(rpcURL, tokenFile, nil)
	if err != nil {
		return nil, err
	}
	return New(l, s, n), nil
}

// Sweeper builds the withdrawal sweep on the enroller's own node client. lock
// is the single-enroller lock the loop holds.
func (e *Enroller) Sweeper(l SweepLedger, lock Lock) (*Sweeper, error) {
	n, ok := e.n.(SweepNode)
	if !ok {
		return nil, errors.New("enroll: the node client cannot withdraw")
	}
	return NewSweeper(l, n, lock), nil
}

// Loop runs the withdrawal pass, then a pass, then a heartbeat, every Interval,
// until ctx ends. A failed or timed-out pass is logged and the next one starts
// over: the loop itself never stops on one.
type Loop struct {
	Interval time.Duration
	// PassTimeout bounds the withdrawal pass plus the pass; the withdrawal pass
	// alone gets at most a third of it.
	PassTimeout time.Duration
	// Settle is how long a new lock holder waits before its first pass.
	Settle time.Duration
	Lock   Lock
	// Settings is read before every pass, so an admin change to the hold-back
	// or the daily budget applies on the next pass without a restart.
	Settings func() Settings
	Pass     func(context.Context, Settings) (Report, error)
	// Fence takes the next ledger epoch (BumpReferenceEnrollEpoch, on the lock's
	// session). It runs before a tenure's first pass and again after a fenced
	// pass, bounded by PassTimeout, and every pass carries the result as
	// Settings.Epoch. nil leaves Epoch 0, which the ledger refuses once any
	// holder has bumped.
	Fence func(context.Context) (int64, error)
	// Withdraw is the withdrawal pass (Sweeper.Pass), given the tenure's epoch;
	// nil skips it. ErrFenced ends the iteration as for Pass.
	Withdraw func(ctx context.Context, epoch int64) error
	// Beat writes this process's heartbeat row; nil skips it.
	Beat   func(context.Context) error
	Logger *slog.Logger

	idle atomic.Int64 // unix nanoseconds when the loop last finished an iteration

	fencedFor time.Time // the tenure epoch was taken for
	epoch     int64
}

// Healthy reports whether the loop is not hung: its last iteration finished
// within the longest an iteration may take (Settle + PassTimeout) plus one
// Interval of now. A heartbeat written on any other schedule must be gated on
// it, or a wedged pass would keep reading as a live enroller.
func (l *Loop) Healthy(now time.Time) bool {
	last := l.idle.Load()
	return last != 0 && now.Sub(time.Unix(0, last)) <= l.Settle+l.PassTimeout+l.Interval
}

func (l *Loop) Run(ctx context.Context) {
	l.idle.Store(time.Now().UnixNano())
	t := time.NewTimer(0)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		t.Reset(l.once(ctx))
		l.idle.Store(time.Now().UnixNano())
	}
}

func (l *Loop) log() *slog.Logger {
	if l.Logger == nil {
		return slog.Default()
	}
	return l.Logger
}

// once runs one iteration and returns the wait before the next.
func (l *Loop) once(ctx context.Context) time.Duration {
	next := l.Interval
	lost, since, ok := l.Lock.Tenure()
	switch wait := l.Settle - time.Since(since); {
	case !ok:
		l.log().Info("ipfs-reference-enroll: not holding the single-enroller lock (another enroller has it); waiting, no pass runs here")
	case wait > 0:
		// Retry as soon as the settle ends rather than an interval later.
		l.log().Info("ipfs-reference-enroll: lock acquired; waiting for any previous holder to stand down", "wait", wait.String())
		next = min(next, wait)
	default:
		l.pass(ctx, lost, since)
	}
	if l.Beat != nil && ctx.Err() == nil {
		if err := l.Beat(ctx); err != nil {
			l.log().Warn("ipfs-reference-enroll: heartbeat write failed", "error", err)
		}
	}
	return next
}

func (l *Loop) pass(ctx context.Context, lost <-chan struct{}, since time.Time) {
	if held, err := l.Lock.ConfirmHeld(ctx); !held {
		l.log().Warn("ipfs-reference-enroll: the lock is not held on its session; no pass runs", "error", err)
		return
	}
	// "Held" may describe a later tenure than the one read above (it ended
	// and was re-acquired in between); that one has not settled.
	select {
	case <-lost:
		l.log().Info("ipfs-reference-enroll: the lock changed hands before the pass; no pass runs")
		return
	default:
	}
	if l.Fence != nil && !l.fencedFor.Equal(since) {
		fctx, cancel := context.WithTimeout(ctx, l.PassTimeout)
		epoch, err := l.Fence(fctx)
		cancel()
		if err != nil {
			l.log().Warn("ipfs-reference-enroll: could not take the ledger epoch; no pass runs", "error", err)
			return
		}
		l.epoch, l.fencedFor = epoch, since
	}
	set := l.Settings()
	set.Epoch = l.epoch
	ctx, cancel := context.WithTimeoutCause(ctx, l.PassTimeout, context.DeadlineExceeded)
	defer cancel()
	ctx, lose := context.WithCancelCause(ctx)
	defer lose(nil)
	go func() {
		select {
		case <-lost:
			lose(errLockLost)
		case <-ctx.Done():
		}
	}()
	// The withdrawal pass, never beside an add (LockKey), and first, so an
	// enrolment backlog cannot starve it.
	if l.Withdraw != nil {
		// A stalled sweep still leaves the pass the rest of the timeout.
		wctx, wcancel := context.WithTimeoutCause(ctx, l.PassTimeout/withdrawShare, context.DeadlineExceeded)
		err := l.Withdraw(wctx, l.epoch)
		timedOut := errors.Is(wctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
		wcancel()
		if l.fencedOut(err, "withdrawal pass") {
			return
		}
		if errors.Is(err, errLockLost) {
			l.log().Warn("ipfs-reference-enroll: the withdrawal pass found the lock lost; no pass runs", "error", err)
			return
		}
		if err != nil {
			l.log().Warn("ipfs-reference-enroll: withdrawal pass failed; the next one retries", "error", err, "cause", context.Cause(ctx))
		}
		if timedOut {
			// A block removal cut off by the deadline may still be running on
			// the node, and the pass adds with pin=false: let it finish first.
			select {
			case <-ctx.Done():
			case <-time.After(l.Settle):
			}
		}
		if ctx.Err() != nil {
			return
		}
	}
	rep, err := l.Pass(ctx, set)
	if l.fencedOut(err, "pass") {
		return
	}
	if err != nil {
		l.log().Warn("ipfs-reference-enroll: pass failed; the next one starts over", "error", err, "cause", context.Cause(ctx))
	} else {
		l.log().Info("ipfs-reference-enroll: pass done", "pinned", rep.Pinned, "failed", rep.Failed, "degraded", rep.Degraded)
	}
}

// fencedOut reports whether err is ErrFenced, and then forgets the epoch: the
// next iteration re-confirms the lock and bumps again. Only the lock's own
// session can bump, so a real holder fenced by a reset epoch (0206 down/up)
// recovers, and a stale one cannot.
func (l *Loop) fencedOut(err error, what string) bool {
	if !errors.Is(err, ErrFenced) {
		return false
	}
	l.fencedFor = time.Time{}
	l.log().Warn("ipfs-reference-enroll: a newer enroller took the ledger epoch; the "+what+" ended and nothing else runs this iteration", "error", err)
	return true
}
