package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/vidra/vidra-core/internal/config"
	"github.com/vidra/vidra-core/internal/instancesettings"
	"github.com/vidra/vidra-core/internal/ipfsreference/enroll"
	"github.com/vidra/vidra-core/internal/leaderlock"
	"github.com/vidra/vidra-core/internal/observability"
	"github.com/vidra/vidra-core/internal/processheartbeat"
	"github.com/vidra/vidra-core/internal/store"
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

// heartbeatRoleEnroll is this process's role on the admin status page (0205).
const heartbeatRoleEnroll = "ipfs-reference-enroll"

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
	// The poller's tick keeps the heartbeat inside the status page's staleness
	// window (a few poll intervals) even while one pass runs for minutes; the
	// loop also beats after every pass.
	heartbeat := processheartbeat.NewWriter(q, poller, processheartbeat.Config{
		Role: heartbeatRoleEnroll, Version: version.Version, Commit: version.Commit})
	poller.WithAfterTick(heartbeat.AfterTick)
	if err := poller.Prime(ctx); err != nil {
		logger.Warn("could not read the settings version; the first poll will reload once", "error", err)
	}
	if _, err := heartbeat.ReapLocal(ctx); err != nil {
		logger.Warn("could not reap this host's exited enroller heartbeats", "error", err)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = heartbeat.Stop(stopCtx)
	}()
	go poller.Run(ctx, logger)

	// The single-enroller lock: a session-level advisory lock on a pinned
	// connection, held while this process lives (enroll.LockKey says why a pass
	// needs it). A second enroller logs and waits; it never runs a pass. If the
	// holding session dies, Postgres frees the lock and the elector stops
	// reporting it held within its check interval.
	lock := leaderlock.New(db.Pool, leaderlock.SingletonCronClass, enroll.LockKey, "ipfs-reference-enroll", logger)
	go lock.Run(ctx)
	// The elector tries at once; give that try a moment so a lone enroller's
	// first pass is not a whole interval late.
	for i := 0; i < 20 && !lock.IsLeader() && ctx.Err() == nil; i++ {
		time.Sleep(100 * time.Millisecond)
	}

	logger.Info("ipfs-reference-enroll starting", "interval", cfg.Interval.String())
	enroll.Loop{
		Interval: cfg.Interval, Locked: lock.IsLeader,
		Settings: func() enroll.Settings {
			return enroll.Settings{
				HoldbackDays:     settings.Int(instancesettings.KeyIPFSReferenceHoldbackDays),
				DailyBudgetBytes: settings.Int(instancesettings.KeyIPFSReferenceDailyBudgetBytes),
				RetryFailedAfter: cfg.RetryFailedAfter, RetryPermanentAfter: cfg.RetryPermanentAfter, Batch: enrollBatch,
			}
		},
		Pass: enroller.Pass,
		// Withdraw stays nil until the withdrawal pass lands (withdraw.go).
		Beat: heartbeat.Beat, Logger: logger,
	}.Run(ctx)
	return nil
}
