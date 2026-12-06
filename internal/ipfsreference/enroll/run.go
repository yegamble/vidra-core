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
// The lock narrows that window; it does not fence. Pass writes through the pool,
// not the lock's session, so a pass whose session has just died keeps writing
// until the loop notices (Lock's tenure ends, or ConfirmHeld at the next pass)
// and cancels it. A new holder waits Settle before its first pass so that the
// previous one has had its check intervals to notice. Real fencing (the writes
// on the lock session, or an epoch column) must land before the withdrawal pass
// is wired in.
const LockKey int32 = 2

// Lock is the single-enroller lock (*leaderlock.Elector).
type Lock interface {
	// Tenure reports whether this process leads, since when, and a channel
	// closed when that ends.
	Tenure() (lost <-chan struct{}, since time.Time, ok bool)
	// ConfirmHeld asks the database, on the lock's own session.
	ConfirmHeld(ctx context.Context) (bool, error)
}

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

// Loop runs a pass, then the withdrawal pass, then a heartbeat, every Interval,
// until ctx ends. A failed or timed-out pass is logged and the next one starts
// over: the loop itself never stops on one.
type Loop struct {
	Interval time.Duration
	// PassTimeout bounds a pass plus its withdrawal pass.
	PassTimeout time.Duration
	// Settle is how long a new lock holder waits before its first pass.
	Settle time.Duration
	Lock   Lock
	// Settings is read before every pass, so an admin change to the hold-back
	// or the daily budget applies on the next pass without a restart.
	Settings func() Settings
	Pass     func(context.Context, Settings) (Report, error)
	// Withdraw is the withdrawal pass; nil skips it.
	Withdraw func(context.Context) error
	// Beat writes this process's heartbeat row; nil skips it.
	Beat   func(context.Context) error
	Logger *slog.Logger

	idle atomic.Int64 // unix nanoseconds when the loop last finished an iteration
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
		l.pass(ctx, lost)
	}
	if l.Beat != nil && ctx.Err() == nil {
		if err := l.Beat(ctx); err != nil {
			l.log().Warn("ipfs-reference-enroll: heartbeat write failed", "error", err)
		}
	}
	return next
}

func (l *Loop) pass(ctx context.Context, lost <-chan struct{}) {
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
	rep, err := l.Pass(ctx, l.Settings())
	if err != nil {
		l.log().Warn("ipfs-reference-enroll: pass failed; the next one starts over", "error", err, "cause", context.Cause(ctx))
	} else {
		l.log().Info("ipfs-reference-enroll: pass done", "pinned", rep.Pinned, "failed", rep.Failed, "degraded", rep.Degraded)
	}
	if l.Withdraw != nil && ctx.Err() == nil {
		if err := l.Withdraw(ctx); err != nil {
			l.log().Warn("ipfs-reference-enroll: withdrawal pass failed", "error", err)
		}
	}
}
