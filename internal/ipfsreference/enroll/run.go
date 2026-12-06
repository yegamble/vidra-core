package enroll

import (
	"context"
	"log/slog"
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
const LockKey int32 = 2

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
// until ctx ends. A failed pass is logged and the next one starts over: the
// loop itself never stops on one.
type Loop struct {
	Interval time.Duration
	// Locked reports whether this process holds the single-enroller lock right
	// now (leaderlock.Elector.IsLeader). Without it the loop only heartbeats.
	Locked func() bool
	// Settings is read before every pass, so an admin change to the hold-back
	// or the daily budget applies on the next pass without a restart.
	Settings func() Settings
	Pass     func(context.Context, Settings) (Report, error)
	// Withdraw is the withdrawal pass; nil skips it.
	Withdraw func(context.Context) error
	// Beat writes this process's heartbeat row; nil skips it.
	Beat   func(context.Context) error
	Logger *slog.Logger
}

func (l Loop) Run(ctx context.Context) {
	t := time.NewTicker(l.Interval)
	defer t.Stop()
	for {
		l.once(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (l Loop) once(ctx context.Context) {
	log := l.Logger
	if log == nil {
		log = slog.Default()
	}
	if !l.Locked() {
		log.Info("ipfs-reference-enroll: not holding the single-enroller lock (another enroller has it); waiting, no pass runs here")
	} else {
		rep, err := l.Pass(ctx, l.Settings())
		if err != nil && ctx.Err() == nil {
			log.Warn("ipfs-reference-enroll: pass failed; the next one starts over", "error", err)
		} else if err == nil {
			log.Info("ipfs-reference-enroll: pass done", "pinned", rep.Pinned, "failed", rep.Failed, "degraded", rep.Degraded)
		}
		if l.Withdraw != nil && ctx.Err() == nil {
			if err := l.Withdraw(ctx); err != nil && ctx.Err() == nil {
				log.Warn("ipfs-reference-enroll: withdrawal pass failed", "error", err)
			}
		}
	}
	if l.Beat != nil && ctx.Err() == nil {
		if err := l.Beat(ctx); err != nil {
			log.Warn("ipfs-reference-enroll: heartbeat write failed", "error", err)
		}
	}
}
