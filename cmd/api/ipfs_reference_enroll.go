package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vidra/vidra-core/internal/config"
	"github.com/vidra/vidra-core/internal/instancesettings"
	"github.com/vidra/vidra-core/internal/ipfsreference/enroll"
	"github.com/vidra/vidra-core/internal/leaderlock"
	"github.com/vidra/vidra-core/internal/observability"
	"github.com/vidra/vidra-core/internal/processheartbeat"
	"github.com/vidra/vidra-core/internal/store"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
	"github.com/vidra/vidra-core/internal/version"
)

// The `ipfs-reference-enroll` subcommand runs the enrolment loop (build plan
// C7c): the only process that holds the reference node's add-capable token, so
// the only one that may import the enroller (kubo/boundary_test.go). Nothing
// starts it unless the vidra meta repo's Compose profile is enabled, with only
// the variables in config.IPFSReferenceEnrollKeys.
//
//	api ipfs-reference-enroll
const ipfsReferenceEnrollUsage = "ipfs-reference-enroll"

// enrollBatch is how many candidates one pass takes; the next pass, an
// interval later, takes the next ones.
const enrollBatch = 25

// enrollLockCheck is how often the enroller's elector checks its lock session.
const enrollLockCheck = 2 * time.Second

func runIPFSReferenceEnroll(args []string) error {
	if len(args) > 0 {
		return fmt.Errorf("takes no arguments (got %q); usage: api %s", args[0], ipfsReferenceEnrollUsage)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runIPFSReferenceEnrollWith(ctx, os.LookupEnv)
}

// runIPFSReferenceEnrollWith runs the loop until ctx ends, reading only the
// enroller's own variables through lookup, never config.Load.
func runIPFSReferenceEnrollWith(ctx context.Context, lookup func(string) (string, bool)) error {
	cfg, err := config.LoadIPFSReferenceEnroll(lookup)
	if err != nil {
		return err
	}
	if cfg.RetryFailedAfter < enroll.MinRetryFailedAfter || cfg.RetryPermanentAfter < enroll.MinRetryPermanentAfter {
		return fmt.Errorf("config: retry delays %s/%s are below the floor %s/%s", cfg.RetryFailedAfter,
			cfg.RetryPermanentAfter, enroll.MinRetryFailedAfter, enroll.MinRetryPermanentAfter)
	}
	logger, err := observability.NewLogger(os.Stdout, cfg.LogLevel, cfg.LogFormat)
	if err != nil {
		return err
	}
	// Unchecked: the enroller only lists and reads, so it must never create a
	// bucket.
	backend, err := buildStorageBackendUnchecked(primaryStorageSpec(cfg.Config))
	if err != nil {
		return fmt.Errorf("storage: %w", err)
	}
	blobs, ok := backend.(enroll.Storage)
	if !ok {
		return fmt.Errorf("storage: backend %q cannot list a prefix", cfg.StorageBackend)
	}
	db, err := store.New(ctx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("database: %w", err)
	}
	defer db.Close()
	q := db.Queries()
	enroller, err := enroll.Dial(q, blobs, cfg.RPCURL, cfg.RPCTokenFile)
	if err != nil {
		return err
	}
	settings, poller, err := originSettings(ctx, q)
	if err != nil {
		return err
	}
	heartbeat := processheartbeat.NewWriter(q, poller, processheartbeat.Config{
		Role:    processheartbeat.RoleIPFSReferenceEnroller, // allowed by migration 0205
		Version: version.Version, Commit: version.Commit})
	logger.Info("ipfs-reference-enroll starting", "interval", cfg.Interval.String(), "pass_timeout", cfg.PassTimeout.String())
	// The single-enroller lock: a session-level advisory lock on a pinned
	// connection, held while this process lives (enroll.LockKey says why a pass
	// needs it; the lock narrows overlap, the ledger epoch fences the ledger
	// writes, and the sweep re-checks both before each removal). A short check interval
	// makes a lost session end the pass within seconds: the elector notices a
	// dead session within two intervals (a tick, then a check bounded by one
	// interval), and a new holder settles for three before its first pass.
	lock := leaderlock.New(db.Pool, leaderlock.SingletonCronClass, enroll.LockKey, "ipfs-reference-enroll", logger).
		WithInterval(enrollLockCheck)
	sweeper, err := enroller.Sweeper(q, lock)
	if err != nil {
		return err
	}
	loop := &enroll.Loop{
		Interval: cfg.Interval, PassTimeout: cfg.PassTimeout, Settle: 3 * enrollLockCheck, Lock: lock,
		Settings: func() enroll.Settings {
			return enroll.Settings{
				HoldbackDays:     settings.Int(instancesettings.KeyIPFSReferenceHoldbackDays),
				DailyBudgetBytes: settings.Int(instancesettings.KeyIPFSReferenceDailyBudgetBytes),
				RetryFailedAfter: cfg.RetryFailedAfter, RetryPermanentAfter: cfg.RetryPermanentAfter, Batch: enrollBatch,
			}
		},
		// Each new tenure takes the next ledger epoch before its first pass, on
		// the lock's own session; the enroller's ledger writes are refused once a
		// newer holder has taken one (migration 0206).
		Fence: func(ctx context.Context) (int64, error) {
			var epoch int64
			// The epoch row is keyed by the very lock the elector holds, read
			// back from it so the two cannot drift.
			class, key := lock.LockID()
			err := lock.OnHeldSession(ctx, func(ctx context.Context, c *pgxpool.Conn) (err error) {
				epoch, err = sqlcgen.New(c).BumpReferenceEnrollEpoch(ctx, sqlcgen.BumpReferenceEnrollEpochParams{
					LockClass: class, LockKey: key})
				return err
			})
			return epoch, err
		},
		Pass: enroller.Pass,
		// The withdrawal sweep runs in the same loop, tenure and epoch as the
		// pass, so never beside an add (enroll.LockKey).
		Withdraw: func(ctx context.Context, epoch int64) error {
			rep, err := sweeper.Pass(ctx, epoch, enrollBatch)
			logSweep(logger, rep.Withdrawn, rep.Pending, rep.Healed)
			return err
		},
		Beat: heartbeat.Beat, Logger: logger,
	}
	// The poller's tick keeps the heartbeat inside the status page's staleness
	// window while a pass runs for minutes, but only while the loop is not hung:
	// a wedged pass must read as a stale enroller, not a live one.
	poller.WithAfterTick(enrollHeartbeatTick(loop.Healthy, heartbeat.AfterTick))
	if err := poller.Prime(ctx); err != nil {
		logger.Warn("could not read the settings version; the first poll will reload once", "error", err)
	}
	if _, err := heartbeat.ReapLocal(ctx); err != nil {
		logger.Warn("could not reap this host's exited enroller heartbeats", "error", err)
	}
	// The elector runs on its own context, cancelled only after loop.Run has
	// returned: on shutdown the lock is released after the pass ends, not as
	// soon as the pass is told to stop.
	lockCtx, stopLock := context.WithCancel(context.WithoutCancel(ctx))
	defer stopLock()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); poller.Run(ctx, logger) }()
	go func() { defer wg.Done(); lock.Run(lockCtx) }()
	// The elector tries at once; give that try a moment so a lone enroller's
	// first look is not a whole interval late.
	for i := 0; i < 20 && !lock.IsLeader() && ctx.Err() == nil; i++ {
		time.Sleep(100 * time.Millisecond)
	}
	loop.Run(ctx)
	stopLock()
	// Join the poller (no beat after the stop below) and the lock (unlocked on
	// its own connection) before the stop and the deferred db.Close.
	wg.Wait()
	stopCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = heartbeat.Stop(stopCtx)
	return nil
}

// logSweep logs a withdrawal pass at Info only when it withdrew or healed a
// row; one that only left rows waiting (it runs every interval) logs at Debug.
func logSweep(lg *slog.Logger, withdrawn, pending, healed int) {
	level := slog.LevelDebug
	if withdrawn+healed > 0 {
		level = slog.LevelInfo
	}
	lg.Log(context.Background(), level, "ipfs-reference-enroll: withdrawal pass", "withdrawn", withdrawn,
		"pending", pending, "healed", healed)
}

// enrollHeartbeatTick gates the poller-tick heartbeat on the loop being live:
// a wedged pass must read as a stale enroller, not a live one.
func enrollHeartbeatTick(healthy func(time.Time) bool, tick func(context.Context, *slog.Logger)) func(context.Context, *slog.Logger) {
	return func(ctx context.Context, lg *slog.Logger) {
		if healthy(time.Now()) {
			tick(ctx, lg)
		}
	}
}
