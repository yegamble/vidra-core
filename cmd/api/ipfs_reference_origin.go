package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/vidra/vidra-core/internal/config"
	"github.com/vidra/vidra-core/internal/instancesettings"
	"github.com/vidra/vidra-core/internal/ipfsreference/origin"
	"github.com/vidra/vidra-core/internal/observability"
	"github.com/vidra/vidra-core/internal/settingsversion"
	"github.com/vidra/vidra-core/internal/storage"
	"github.com/vidra/vidra-core/internal/store"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// The `ipfs-reference-origin` subcommand is the reference IPFS node's only way
// to the bucket (spec §0.3): it runs internal/ipfsreference/origin against the
// ledger in Postgres and the configured storage. It needs no Kubo access at
// all. Nothing starts it unless the vidra meta repo's Compose profile is
// enabled, which runs it from the api image with only the variables in
// config.IPFSReferenceOriginKeys (database, storage, bind address, logging):
//
//	api ipfs-reference-origin
const ipfsReferenceOriginUsage = "ipfs-reference-origin"

const (
	// originFlushEvery moves byte counts to Postgres; a crash loses at most this
	// much of them. originFirstFlushRetry paces the wait for the first flush.
	originFlushEvery      = 10 * time.Second
	originFirstFlushRetry = 2 * time.Second
	originShutdownGrace   = 20 * time.Second
)

// referenceLedger is the slice of the generated queries the origin uses.
type referenceLedger interface {
	ReferenceObjectApproval(ctx context.Context, oid string) (sqlcgen.ReferenceObjectApprovalRow, error)
	AddReferenceOriginBudgetBytes(ctx context.Context, arg sqlcgen.AddReferenceOriginBudgetBytesParams) (int64, error)
}

// originGroupRole is the NOLOGIN group (0203, 0204) the origin's login joins.
const originGroupRole = "vidra_ipfs_reference_origin"

type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// checkOriginDatabaseRole refuses any login broader than, or outside, the group
// (the api's, the migrator's, a superuser's, a write-all role's).
func checkOriginDatabaseRole(ctx context.Context, db rowQuerier) error {
	var who string
	var why *string
	if err := db.QueryRow(ctx, `SELECT current_user::text, CASE
		WHEN EXISTS (SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = 'public' AND pg_has_role(c.relowner, 'MEMBER')) THEN 'owns (or may act as the owner of) tables'
		WHEN EXISTS (SELECT 1 FROM unnest(ARRAY['ipfs_reference_pins', 'ipfs_reference_objects', 'ipfs_reference_budget_days']) t
			WHERE has_table_privilege(to_regclass('public.' || t), 'INSERT,UPDATE,DELETE')) THEN 'can write the reference ledger or byte counters'
		WHEN has_table_privilege(to_regclass('public.users'), 'SELECT')
			OR has_any_column_privilege(to_regclass('public.users'), 'SELECT') THEN 'can read the users table'
		WHEN NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1 AND pg_has_role(oid, 'USAGE'))
			THEN 'does not inherit ' || $1 END`, originGroupRole).Scan(&who, &why); err != nil {
		return fmt.Errorf("database: checking the origin's role: %w", err)
	}
	if why == nil {
		return nil
	}
	return fmt.Errorf("database: refusing to start: user %q %s, so it is not the origin's own login; "+
		"set DATABASE_URL to a login that is a member of %s and nothing else, never the api's credentials "+
		"(docs/operations.md, \"Reference origin\")", who, *why, originGroupRole)
}

func runIPFSReferenceOrigin(args []string) error {
	if len(args) > 0 {
		return fmt.Errorf("takes no arguments (got %q); usage: api %s", args[0], ipfsReferenceOriginUsage)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runIPFSReferenceOriginWith(ctx, os.LookupEnv)
}

// runIPFSReferenceOriginWith runs the origin until ctx ends, reading its
// configuration only through lookup and only the origin's own variables: not
// config.Load, which would make the container hold every server secret.
func runIPFSReferenceOriginWith(ctx context.Context, lookup func(string) (string, bool)) error {
	cfg, err := config.LoadIPFSReferenceOrigin(lookup)
	if err != nil {
		return err
	}
	logger, err := observability.NewLogger(os.Stdout, cfg.LogLevel, cfg.LogFormat)
	if err != nil {
		return err
	}
	db, err := store.New(ctx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("database: %w", err)
	}
	defer db.Close()
	if err := checkOriginDatabaseRole(ctx, db.Pool); err != nil {
		return err
	}
	// Unchecked: this process reads, so it must never create a bucket. S3's
	// client follows no redirects (minio-go), local storage has none.
	backend, err := buildStorageBackendUnchecked(primaryStorageSpec(cfg))
	if err != nil {
		return fmt.Errorf("storage: %w", err)
	}
	blobs, ok := backend.(storage.RangeReader)
	if !ok {
		return fmt.Errorf("storage: backend %q cannot read a bounded range", cfg.StorageBackend)
	}
	q := db.Queries()
	settings, poller, err := originSettings(ctx, q)
	if err != nil {
		return err
	}
	if err := poller.Prime(ctx); err != nil {
		logger.Warn("could not read the settings version; the first poll will reload once", "error", err)
	}
	go poller.Run(ctx, logger)

	addr := cfg.IPFSReferenceOriginAddr
	logger.Info("ipfs-reference-origin starting", "addr", addr)
	return originServer{
		handler: newReferenceOriginHandler(q, blobs, settingsLimits{settings}), sink: ledgerSink{q},
		listen:     func() (net.Listener, error) { return net.Listen("tcp", addr) },
		flushEvery: originFlushEvery, retryEvery: originFirstFlushRetry, logger: logger,
	}.run(ctx)
}

// originSettings loads the two limits, admin settings with fixed defaults, and
// the poller that re-reads them after an admin change on another process, so a
// new value applies without a restart.
func originSettings(ctx context.Context, q *sqlcgen.Queries) (*instancesettings.Service, *settingsversion.Poller, error) {
	settings := instancesettings.NewService(q, instancesettings.Defaults{})
	if err := settings.Load(ctx); err != nil {
		return nil, nil, fmt.Errorf("instance settings: %w", err)
	}
	return settings, settingsversion.New(q, settingsversion.DefaultInterval,
		settingsversion.Cache{Name: "instance settings", Reload: settings.Load}), nil
}

func newReferenceOriginHandler(l referenceLedger, blobs storage.RangeReader, limits origin.Limits) *origin.Handler {
	return origin.New(ledgerApprover{l}, blobRanges{blobs}, limits, origin.Options{CacheTTL: origin.MaxApprovalTTL})
}

// newOriginHTTPServer bounds every phase of a connection. The write timeout
// outlasts the handler's storage deadline, so a slow bucket ends in the
// handler's 502, not a cut connection.
func newOriginHTTPServer(h http.Handler) *http.Server {
	return &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		WriteTimeout: origin.DefaultReadTimeout + 15*time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 8 << 10}
}

type originServer struct {
	handler                *origin.Handler
	sink                   origin.BudgetSink
	listen                 func() (net.Listener, error)
	flushEvery, retryEvery time.Duration
	logger                 *slog.Logger
}

// run serves until ctx ends. It does not listen until a first Flush succeeds,
// because the daily enrolment cap counts from the total that Flush learns:
// serving before it would start the cap at zero after every restart.
func (s originServer) run(ctx context.Context) error {
	log := s.logger
	if log == nil {
		log = slog.Default()
	}
	for err := s.handler.Flush(ctx, s.sink); err != nil; err = s.handler.Flush(ctx, s.sink) {
		log.Warn("ipfs-reference-origin: budget flush failed; not serving until one succeeds", "error", err)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(s.retryEvery):
		}
	}
	ln, err := s.listen()
	if err != nil {
		return err
	}
	srv := newOriginHTTPServer(s.handler)
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	tick := time.NewTicker(s.flushEvery)
	defer tick.Stop()
	var serveErr error
loop:
	for {
		select {
		case <-ctx.Done():
			break loop
		case serveErr = <-served:
			break loop
		case <-tick.C:
			if err := s.handler.Flush(ctx, s.sink); err != nil {
				log.Warn("ipfs-reference-origin: budget flush failed; counts stay pending", "error", err)
			}
		}
	}
	shutCtx, cancel := context.WithTimeout(context.Background(), originShutdownGrace)
	defer cancel()
	_ = srv.Shutdown(shutCtx)
	if err := s.handler.Flush(shutCtx, s.sink); err != nil {
		log.Error("ipfs-reference-origin: final budget flush failed; unflushed counts are lost", "error", err)
	}
	if errors.Is(serveErr, http.ErrServerClosed) {
		return nil
	}
	return serveErr
}

// ledgerApprover answers from ReferenceObjectApproval. No row is "not
// approved" (404), never an error (503). The answer is deterministic: oid is
// the objects table's primary key and InsertReferenceObject never moves an oid
// to another pin, so an oid has one pin, and the eligibility view has one row
// per video. The handler then refuses it for any video id but that pin's.
type ledgerApprover struct{ l referenceLedger }

func (a ledgerApprover) Approve(ctx context.Context, oid string) (origin.Object, bool, error) {
	row, err := a.l.ReferenceObjectApproval(ctx, oid)
	if errors.Is(err, pgx.ErrNoRows) {
		return origin.Object{}, false, nil
	}
	if err != nil {
		return origin.Object{}, false, err
	}
	// No hash on record (0202) is "", which the handler reads as size-only; the
	// node still hash-checks every block against its CID.
	var sum string
	if row.Sha256 != nil {
		sum = *row.Sha256
	}
	return origin.Object{VideoID: row.VideoID.String(), ObjectKey: row.ObjectKey, Size: row.Size,
		SHA256: sum, State: row.State}, true, nil
}

type ledgerSink struct{ l referenceLedger }

func (s ledgerSink) AddBudgetBytes(ctx context.Context, consumer string, n int64) (int64, error) {
	return s.l.AddReferenceOriginBudgetBytes(ctx, sqlcgen.AddReferenceOriginBudgetBytesParams{Consumer: consumer, Bytes: n})
}

type settingsLimits struct{ s *instancesettings.Service }

func (l settingsLimits) ReferenceLimits() (int64, int64) {
	return l.s.Int(instancesettings.KeyIPFSReferenceDailyBudgetBytes),
		l.s.Int(instancesettings.KeyIPFSReferenceGatewayBytesPerSecond)
}

// blobRanges reads exactly the requested bytes through the storage seam's
// bounded range read: one closed `bytes=start-end` GET on S3, a section read on
// local disk, so the bucket never sends more than the budget counts. The
// handler's deadline rides on ctx; the local file ignores a context, so each
// read checks it.
type blobRanges struct{ b storage.RangeReader }

func (r blobRanges) ReadRange(ctx context.Context, key string, start, length int64) (io.ReadCloser, int64, error) {
	rc, total, err := r.b.OpenRange(ctx, key, start, length)
	if err != nil {
		return nil, 0, err
	}
	return ctxReadCloser{ctx: ctx, r: rc, c: rc}, total, nil
}

type ctxReadCloser struct {
	ctx context.Context
	r   io.Reader
	c   io.Closer
}

func (c ctxReadCloser) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

func (c ctxReadCloser) Close() error { return c.c.Close() }
