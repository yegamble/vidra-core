// Package cdnpurge is the durable half of the CDN invalidation seam: the queue
// (migration 0137) behind every edge purge that cannot finish inside the
// request that caused it.
//
// # What it is for
//
// internal/httpapi's media_purge.go fires an IMMEDIATE, detached fan-out at the
// moment an edge-cached object becomes wrong — a deletion, a privacy flip, a
// download gate closing. That is the right shape for the common case and stays
// exactly as it was. What it cannot do is anything that outlives one process:
//
//   - A REJECTED PURGE. Measured against a caching edge (docs/release-readiness.md,
//     "A32/A33 delivery"), eighteen purges rejected with 500 produced one warning
//     line and no second attempt; thirty seconds later the edge was still serving
//     the deleted video's poster. An edge answering 500 is an outage, not a
//     verdict, and the correct answer is the exponential backoff every other
//     queue in this schema already uses.
//   - AN ACCOUNT DELETION. One click cascades N channels' videos away. The URLs
//     have to be captured before the rows that name them disappear, and an api
//     restart between the capture and the purge must not lose them.
//   - THE INSTANCE-WIDE downloads_enabled TOGGLE. Closing it revokes several
//     URLs on EVERY public video at once — a walk over the whole catalogue, which
//     needs a lease and a resumable cursor rather than a detached goroutine that
//     a restart silently abandons half-way.
//
// # Why the paths live in the database
//
// media_purge.go refuses to LOG a media path, because the operator-supplied
// purge template can carry a credential in its query string and a log line must
// not become the place that leaks. Storing a path is a different question with a
// different answer: what is stored is this api's own ROUTE path
// (/api/v1/videos/<id>/thumbnail), every component of which is already a column
// of this database, and the DELIVERY_CDN_PURGE_* configuration never reaches
// this package at all — it stays behind the Purger seam, in internal/cdn.
//
// # Where it runs
//
// In whatever process runs background workers, which is why nothing here
// depends on internal/httpapi: cmd/api does not construct httpapi.Server at
// VIDRA_ROLE=worker. The media route grammar it needs is internal/mediaroute's,
// shared with the request handlers so a takedown and a viewer name the same URL.
package cdnpurge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vidra/vidra-core/internal/audit"
	"github.com/vidra/vidra-core/internal/mediaroute"
	"github.com/vidra/vidra-core/internal/observability"
	"github.com/vidra/vidra-core/internal/retry"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// Reason labels why a job exists. A closed vocabulary this package writes —
// never free text from a request — because it reaches an operator's screen.
const (
	// ReasonRetry is a URL set an immediate pass could not invalidate.
	ReasonRetry = "retry"
	// ReasonAccountDelete is the snapshot taken before an account's cascade.
	ReasonAccountDelete = "account_delete"
	// ReasonAccountHidden is the same URL set for an account that was banned,
	// closed, or suspended with its content hidden.
	ReasonAccountHidden = "account_hidden"
	// ReasonDownloadsRevoked is the instance-wide downloads_enabled walk.
	ReasonDownloadsRevoked = "downloads_revoked"
	// ReasonDerivedChange is a transcode write's purge of the unversioned
	// derived routes (DerivedChange). Unlike a retry, the queue's attempt at
	// it is the FIRST pass, which is why it has its own label.
	ReasonDerivedChange = "derived_change"
)

// Job kinds, matching the CHECK constraint in 0137.
const (
	kindURLs             = "urls"
	kindDownloadsRevoked = "downloads_revoked"
)

// The retry schedule. base doubled per attempt already spent, capped — the
// arithmetic every queue-backed worker here shares (internal/retry).
//
// WHY THESE NUMBERS. The failure being scheduled against is a third-party edge
// that has stopped accepting invalidations, and the two ways to get it wrong are
// symmetric: retry too fast and a purge storm arrives at an API that is already
// rate-limiting, retry too slowly and wrong bytes stay served for a shift. One
// minute is far longer than any transient 5xx and far shorter than a CDN's own
// default TTL; one hour is the ceiling because an edge down for an hour is an
// incident an operator is already handling, and eight attempts spends
// 1+2+4+8+16+32+60 = 123 MINUTES of wall clock after the immediate pass before
// giving up. So the honest sentence for an operator is: a transient edge failure
// self-heals within about two hours, and anything that has not healed by then is
// on the dead-letter list with its URLs intact.
const (
	// DefaultRetryBase is the delay before the first persisted retry.
	DefaultRetryBase = time.Minute
	// DefaultRetryMax caps the doubling.
	DefaultRetryMax = time.Hour
	// DefaultMaxAttempts counts the IMMEDIATE pass as attempt 1, so this is
	// seven persisted retries.
	DefaultMaxAttempts = 8
	// DefaultLease is how long a claimed job is another worker's to finish. It
	// is sized for the catalogue walk's batch (hundreds of sequential
	// third-party calls), not for the one-URL retry.
	DefaultLease = 10 * time.Minute
	// DefaultWalkPage is how many videos one batch of the downloads-revocation
	// walk covers. Each video is up to a handful of purge calls, so a page is a
	// few hundred sequential HTTP requests — enough that the walk finishes a
	// large catalogue in minutes, small enough that a restart re-does at most
	// one page.
	DefaultWalkPage = 100
	// DefaultDoneTTL / DefaultFailedTTL are how long finished rows are kept. A
	// success is a fact about the past; a dead letter is a to-do list, and is
	// kept for a fortnight so a takedown that failed over a weekend is still
	// on screen on Monday.
	DefaultDoneTTL   = 7 * 24 * time.Hour
	DefaultFailedTTL = 14 * 24 * time.Hour
)

// maxJobPaths bounds one enqueued URL set. It matches media_purge.go's
// MaxVideoPurgePaths (hls_tree.go) for the same reason that cap exists — every path is a
// third-party HTTP call — and additionally keeps the jsonb column inside the
// size CHECK 0137 declares.
const maxJobPaths = 5000

// Purger invalidates ONE media route path at the edge. It is
// delivery.Resolver.Purge, handed in as a func so nothing here knows what a CDN
// is; a nil Purger means no CDN is configured, and NewService returns nil.
type Purger func(ctx context.Context, mediaPath string) error

// Recorder files one immediate pass's outcome with the in-process counters the
// admin status page reads (internal/httpapi's cdn_purge block). It is a func
// because those counters are process-wide state that belongs to the surface
// that renders them, and a worker-only process has no such surface — a nil
// Recorder is the correct wiring there, not a missing one.
type Recorder func(purged, failed int, complete bool)

// Auditor files one JOB OUTCOME in the durable audit trail. *audit.Service
// satisfies it directly; the tests substitute a real service over a fake repo,
// which is the point of taking the envelope type rather than a bag of scalars —
// an unallowed metadata key or a malformed action is refused by
// audit.normalizeEvent, and that refusal must be a test failure here rather
// than a row that silently never appears in production.
//
// A nil Auditor writes nothing and is the correct wiring for an install with no
// audit service, not a missing one.
type Auditor interface {
	Record(ctx context.Context, ev audit.Event) error
}

// Repository is the data access this package needs. *sqlcgen.Queries satisfies
// it directly; tests substitute an in-memory fake.
type Repository interface {
	EnqueueCDNPurgeURLs(ctx context.Context, arg sqlcgen.EnqueueCDNPurgeURLsParams) (uuid.UUID, error)
	EnqueueCDNPurgeDownloadsRevoked(ctx context.Context) (uuid.UUID, error)
	ClaimDueCDNPurgeJobs(ctx context.Context, arg sqlcgen.ClaimDueCDNPurgeJobsParams) ([]sqlcgen.ClaimDueCDNPurgeJobsRow, error)
	CompleteCDNPurgeJob(ctx context.Context, arg sqlcgen.CompleteCDNPurgeJobParams) error
	AdvanceCDNPurgeWalk(ctx context.Context, arg sqlcgen.AdvanceCDNPurgeWalkParams) error
	RescheduleCDNPurgeJob(ctx context.Context, arg sqlcgen.RescheduleCDNPurgeJobParams) error
	FailCDNPurgeJob(ctx context.Context, arg sqlcgen.FailCDNPurgeJobParams) error
	DeleteFinishedCDNPurgeJobs(ctx context.Context, arg sqlcgen.DeleteFinishedCDNPurgeJobsParams) (int64, error)
	ListPublicDownloadableVideoIDs(ctx context.Context, arg sqlcgen.ListPublicDownloadableVideoIDsParams) ([]uuid.UUID, error)
	ListVideoDownloadFacts(ctx context.Context, videoID uuid.UUID) (sqlcgen.ListVideoDownloadFactsRow, error)
	CDNPurgeJobStats(ctx context.Context) (sqlcgen.CDNPurgeJobStatsRow, error)
}

// Service owns the queue.
type Service struct {
	repo   Repository
	purge  Purger
	record Recorder
	audit  Auditor
	// edgeAvailable, when set, says whether the edge has an invalidation path
	// at all. Only PurgeHook consults it — see WithEdgeAvailable.
	edgeAvailable func() bool
	logger        *slog.Logger
	now           func() time.Time

	retryBase   time.Duration
	retryMax    time.Duration
	maxAttempts int
	lease       time.Duration
	walkPage    int
	doneTTL     time.Duration
	failedTTL   time.Duration
}

// Option configures the service.
type Option func(*Service)

// WithLogger sets the logger. WithClock, WithRetry, WithLease and WithWalkPage
// exist for the tests, which cannot wait a minute to observe a backoff.
func WithLogger(l *slog.Logger) Option { return func(s *Service) { s.logger = l } }

// WithRecorder wires the in-process purge counters.
func WithRecorder(r Recorder) Option { return func(s *Service) { s.record = r } }

// WithEdgeAvailable tells the service whether the edge can be purged at all
// (cdn.Provider.CanPurge). It gates PurgeHook ONLY: a batch writer that would
// otherwise make one doomed queue row per replaced poster gets a nil hook
// instead. The request-path entry points are deliberately left alone — they
// already run against such an edge today, and changing what they queue is not
// this option's business.
func WithEdgeAvailable(available func() bool) Option {
	return func(s *Service) { s.edgeAvailable = available }
}

// WithAuditor wires the durable audit trail.
func WithAuditor(a Auditor) Option { return func(s *Service) { s.audit = a } }

func WithClock(now func() time.Time) Option {
	return func(s *Service) {
		if now != nil {
			s.now = now
		}
	}
}

func WithRetry(base, max time.Duration, maxAttempts int) Option {
	return func(s *Service) {
		if base > 0 {
			s.retryBase = base
		}
		if max > 0 {
			s.retryMax = max
		}
		if maxAttempts > 0 {
			s.maxAttempts = maxAttempts
		}
	}
}

func WithLease(d time.Duration) Option {
	return func(s *Service) {
		if d > 0 {
			s.lease = d
		}
	}
}

func WithWalkPage(n int) Option {
	return func(s *Service) {
		if n > 0 {
			s.walkPage = n
		}
	}
}

// NewService builds the queue service, or returns nil when there is nothing for
// it to do.
//
// A nil Purger is the "no CDN configured" case every install has by default,
// and returning nil rather than an inert service is the same free-by-default
// gate media_purge.go's cdnConfigured() applies: with no edge there is provably
// no shared copy, so a queue would spend a claim query every ten seconds to
// invalidate nothing. Every method below is nil-receiver safe, so callers do not
// branch.
func NewService(repo Repository, purge Purger, opts ...Option) *Service {
	if repo == nil || purge == nil {
		return nil
	}
	s := &Service{
		repo:        repo,
		purge:       purge,
		logger:      slog.Default(),
		now:         time.Now,
		retryBase:   DefaultRetryBase,
		retryMax:    DefaultRetryMax,
		maxAttempts: DefaultMaxAttempts,
		lease:       DefaultLease,
		walkPage:    DefaultWalkPage,
		doneTTL:     DefaultDoneTTL,
		failedTTL:   DefaultFailedTTL,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// EnqueueRetry persists a URL set an IMMEDIATE pass could not invalidate, so a
// later attempt finishes what it started.
//
// attemptsSpent is how many attempts the caller has already made — 1 from
// media_purge.go's immediate fan-out — so the first persisted retry lands one
// base delay from now rather than immediately, and the attempt budget is shared
// between the two halves rather than restarted here.
func (s *Service) EnqueueRetry(ctx context.Context, paths []string, complete bool, attemptsSpent int) {
	s.enqueueURLs(ctx, ReasonRetry, paths, complete, attemptsSpent)
}

// EnqueueSnapshot persists a URL set captured BEFORE a state change that no
// immediate pass will cover — today, an account deletion's cascade. It is due
// straight away: the next drain is its first attempt.
//
// It is deliberately NOT an immediate goroutine plus a retry row. The point of
// the queue for this family is that the intent survives the process, and a
// fan-out that starts in a request and is only persisted once it fails would
// lose exactly the case a restart mid-cascade produces.
func (s *Service) EnqueueSnapshot(ctx context.Context, reason string, paths []string, complete bool) {
	// One job per maxJobPaths: an account's catalogue is easily more than one
	// job may carry, and the cap would leave the rest at the edge.
	paths = dedupe(paths)
	part := 0
	for ; len(paths) > maxJobPaths; part++ {
		s.EnqueueSnapshotPart(ctx, reason, paths[:maxJobPaths], complete, part)
		paths = paths[maxJobPaths:]
	}
	s.EnqueueSnapshotPart(ctx, reason, paths, complete, part)
}

// snapshotPartSpacing is how much later each further job of one snapshot falls
// due. The queue is oldest-first and a full job takes minutes, so without it one
// large account would hold up every later purge until it was through.
const snapshotPartSpacing = 10 * time.Minute

// EnqueueSnapshotPart queues job number part (from 0) of a snapshot whose
// caller splits it, at most maxJobPaths URLs each.
func (s *Service) EnqueueSnapshotPart(ctx context.Context, reason string, paths []string, complete bool, part int) {
	s.enqueueURLsAfter(ctx, reason, paths, complete, 0, time.Duration(part)*snapshotPartSpacing)
}

// enqueueURLs reports whether the set is safely in the queue (an empty set is).
func (s *Service) enqueueURLs(ctx context.Context, reason string, paths []string, complete bool, attemptsSpent int) bool {
	return s.enqueueURLsAfter(ctx, reason, paths, complete, attemptsSpent, 0)
}

func (s *Service) enqueueURLsAfter(ctx context.Context, reason string, paths []string, complete bool, attemptsSpent int, delay time.Duration) bool {
	if s == nil {
		return true
	}
	paths = dedupe(paths)
	if len(paths) == 0 {
		return true
	}
	if len(paths) > maxJobPaths {
		// The set is capped rather than dropped, and the cap is REPORTED as
		// incompleteness: a truncated takedown that claimed to be whole is
		// worse than one that says which half it covered.
		paths = paths[:maxJobPaths]
		complete = false
	}
	blob, err := json.Marshal(paths)
	if err != nil {
		s.logger.WarnContext(ctx, "cdn purge could not be queued; the edge may still be serving these objects",
			"reason", reason, "urls", len(paths))
		return false
	}
	due := s.now().Add(delay)
	if attemptsSpent > 0 {
		due = due.Add(retry.Backoff(attemptsSpent, s.retryBase, s.retryMax))
	}
	if _, err := s.repo.EnqueueCDNPurgeURLs(ctx, sqlcgen.EnqueueCDNPurgeURLsParams{
		Reason:         reason,
		Urls:           blob,
		UrlSetComplete: complete,
		Attempts:       int32(attemptsSpent),
		NextAttemptAt:  due,
	}); err != nil {
		// Never a failed request: the mutation that caused this has already
		// committed, and turning a successful deletion into a 5xx because a
		// third-party cache might be stale would be strictly worse than the
		// stale copy. No path in the log, as everywhere in the purge seam.
		s.logger.WarnContext(ctx, "cdn purge could not be queued; the edge may still be serving these objects",
			"reason", reason, "urls", len(paths))
		return false
	}
	return true
}

// EnqueueDownloadsRevoked starts the catalogue walk the instance-wide
// downloads_enabled toggle needs when it closes.
//
// A second flip while a walk is still in flight adds nothing (ON CONFLICT DO
// NOTHING against 0137's partial unique index): the walk already covers the
// whole catalogue, and a duplicate would only double the third-party call
// volume for the same result.
func (s *Service) EnqueueDownloadsRevoked(ctx context.Context) {
	if s == nil {
		return
	}
	// pgx.ErrNoRows is the ON CONFLICT DO NOTHING no-op — "a walk is already
	// queued" — which is the success case, not a failure.
	if _, err := s.repo.EnqueueCDNPurgeDownloadsRevoked(ctx); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		s.logger.WarnContext(ctx, "cdn purge walk could not be queued; the edge may still be serving downloads that are now revoked")
	}
}

// DrainOnce claims up to limit due jobs and runs each one, returning how many it
// finished (done, dead-lettered, or advanced by one batch).
//
// Per-job failures are recorded IN THE QUEUE — rescheduled with backoff or
// dead-lettered — so the only error this returns is the claim query's.
func (s *Service) DrainOnce(ctx context.Context, limit int) (int, error) {
	if s == nil {
		return 0, nil
	}
	if limit <= 0 {
		limit = 1
	}
	rows, err := s.repo.ClaimDueCDNPurgeJobs(ctx, sqlcgen.ClaimDueCDNPurgeJobsParams{
		LeaseSeconds: s.lease.Seconds(),
		ClaimLimit:   int32(limit),
	})
	if err != nil {
		return 0, fmt.Errorf("cdnpurge: claim: %w", err)
	}
	handled := 0
	for _, row := range rows {
		if row.Kind == kindDownloadsRevoked {
			s.runWalkBatch(ctx, row)
		} else {
			s.runURLJob(ctx, row)
		}
		handled++
	}
	return handled, nil
}

// auditJobOutcome files one row for a job that has REACHED AN OUTCOME — every
// URL invalidated, or the attempt cap spent — and nothing for the attempts in
// between.
//
// WHY OUTCOMES ONLY. A retry ladder is up to seven scheduled attempts per job;
// writing one row each would make a single flapping edge the bulk of a quiet
// instance's security trail, which is how an audit log stops being read. The
// per-attempt record already exists in the right place: the queue row carries
// attempts, next_attempt_at and last_error, and the admin jobs page renders it.
//
// WHY NOT THE IMMEDIATE PASS. A purge fired inside a request is reported by the
// request's own audited act (content.video.delete, auth.account.delete,
// admin.instance.update, content.video.transcode). What had no durable record
// at all before this is the half that finishes LATER, in another process, after
// that act returned — and, for a dead letter, the fact that it never finished.
//
// The write is best-effort and never changes the job's fate: the invalidation
// has already happened (or already given up), and failing the queue because the
// trail could not be written would turn a bookkeeping problem into a stale
// public copy.
func (s *Service) auditJobOutcome(ctx context.Context, row sqlcgen.ClaimDueCDNPurgeJobsRow, deadLettered bool, purged, failed, attempts int32) {
	if s == nil || s.audit == nil {
		return
	}
	// A derived-change job that succeeds on its first attempt IS the immediate
	// pass, made here only so that it survives a draining worker — and the
	// transcode it follows is already its audited act. One row per transcode
	// would bury the takedowns this trail exists for. Anything else about it
	// is still news: a success that needed retries, and a dead letter.
	if row.Reason == ReasonDerivedChange && !deadLettered && attempts <= 1 {
		return
	}
	action, result := observability.ActionCDNPurgeCompleted, "success"
	if deadLettered {
		action, result = observability.ActionCDNPurgeDeadLettered, "failure"
	}
	ev := audit.Event{
		Action: action,
		Result: result,
		// The queue is not a person and not an API caller: nobody asked for
		// THIS attempt, a ticker did.
		Actor: audit.ActorSnapshot{Kind: "system"},
		JobID: row.ID,
		Metadata: []audit.MetadataField{
			// The closed job-reason vocabulary (retry, account_delete,
			// account_hidden, downloads_revoked, derived_change) — this package's own constant, never text
			// from a request.
			{Key: "reason_code", Value: row.Reason},
			// How many URLs THIS outcome was handed. A catalogue walk names no
			// fixed set (it discovers pages as it goes), so its url_count is 0
			// and `purged` is the running total that matters there.
			{Key: "url_count", Value: strconv.Itoa(len(decodePaths(row.Urls)))},
			{Key: "purged", Value: strconv.Itoa(int(purged))},
			{Key: "failed", Value: strconv.Itoa(int(failed))},
			{Key: "attempts", Value: strconv.Itoa(int(attempts))},
		},
	}
	if err := s.audit.Record(ctx, ev); err != nil {
		s.logger.WarnContext(ctx, "cdn purge outcome could not be audited", "job_id", row.ID.String(), "action", action)
	}
}

// runURLJob issues one attempt at a fixed URL set.
//
// The set is REWRITTEN to what is still unpurged, which is what makes a retry
// cheap and correct: the edge never sees a second call for a URL it already
// accepted, and the row's own `urls` column doubles as the record of exactly
// what may still be stale.
func (s *Service) runURLJob(ctx context.Context, row sqlcgen.ClaimDueCDNPurgeJobsRow) {
	paths := decodePaths(row.Urls)
	remaining, purged, lastErr := s.purgeAll(ctx, paths)
	total := row.Purged + int32(purged)

	if len(remaining) == 0 {
		if err := s.repo.CompleteCDNPurgeJob(ctx, sqlcgen.CompleteCDNPurgeJobParams{ID: row.ID, Purged: total}); err != nil {
			s.logger.WarnContext(ctx, "cdn purge job completed but could not be recorded", "job_id", row.ID.String())
		}
		s.auditJobOutcome(ctx, row, false, total, 0, row.Attempts+1)
		if !row.UrlSetComplete {
			// Every URL this job could NAME is gone from the edge, and the job
			// still leaves something behind. Saying so is the difference between
			// "the takedown is finished" and "the takedown is as finished as it
			// can be" — see AddHLSTreePaths for what cannot be named.
			s.logger.WarnContext(ctx, "cdn purge finished from an incomplete URL set; the edge may still hold objects this instance cannot name",
				"job_id", row.ID.String(), "reason", row.Reason, "purged", total)
		}
		return
	}

	blob, err := json.Marshal(remaining)
	if err != nil {
		blob = []byte("[]")
	}
	spent := row.Attempts + 1
	summary := purgeErrorSummary(lastErr, len(remaining))
	if int(spent) >= s.maxAttempts {
		if err := s.repo.FailCDNPurgeJob(ctx, sqlcgen.FailCDNPurgeJobParams{
			ID: row.ID, Urls: blob, Purged: total, LastError: summary,
		}); err != nil {
			s.logger.WarnContext(ctx, "cdn purge dead letter could not be recorded", "job_id", row.ID.String())
			return
		}
		s.auditJobOutcome(ctx, row, true, total, int32(len(remaining)), spent)
		// The ONE line an operator has to act on: after this the edge keeps the
		// objects until its own TTL, and nothing else will try again.
		s.logger.ErrorContext(ctx, "cdn purge gave up after the attempt cap; the edge is still serving these objects and must be invalidated by hand",
			"job_id", row.ID.String(),
			"reason", row.Reason,
			"attempts", spent,
			"purged", total,
			"unpurged", len(remaining),
			"cause", summary)
		return
	}
	next := s.now().Add(retry.Backoff(int(spent), s.retryBase, s.retryMax))
	if err := s.repo.RescheduleCDNPurgeJob(ctx, sqlcgen.RescheduleCDNPurgeJobParams{
		ID: row.ID, Urls: blob, Purged: total, NextAttemptAt: next, LastError: summary,
	}); err != nil {
		s.logger.WarnContext(ctx, "cdn purge retry could not be scheduled", "job_id", row.ID.String())
	}
}

// runWalkBatch advances the downloads-revocation walk by one page.
//
// THE CURSOR ADVANCES EVEN WHEN A PURGE IN THE BATCH FAILED, and the failures
// are re-queued as their own retry job. A walk is not a transaction: a single
// video whose purge the edge keeps rejecting must not hold the other thirteen
// thousand hostage, and a retry ladder per URL set is exactly the machinery that
// already exists. What the walk row keeps is url_set_complete, so "the walk
// finished" and "the walk finished cleanly" stay different answers.
func (s *Service) runWalkBatch(ctx context.Context, row sqlcgen.ClaimDueCDNPurgeJobsRow) {
	after := uuid.Nil
	if row.CursorVideoID.Valid {
		after = uuid.UUID(row.CursorVideoID.Bytes)
	}
	ids, err := s.repo.ListPublicDownloadableVideoIDs(ctx, sqlcgen.ListPublicDownloadableVideoIDsParams{
		After:     after,
		PageLimit: int32(s.walkPage),
	})
	if err != nil {
		// A read failure is not a purge failure: reschedule with backoff and
		// keep the cursor, so the walk resumes where it was.
		s.rescheduleWalk(ctx, row, "the catalogue could not be read")
		return
	}
	if len(ids) == 0 {
		if cerr := s.repo.CompleteCDNPurgeJob(ctx, sqlcgen.CompleteCDNPurgeJobParams{ID: row.ID, Purged: row.Purged}); cerr != nil {
			s.logger.WarnContext(ctx, "cdn purge walk completed but could not be recorded", "job_id", row.ID.String())
			return
		}
		s.auditJobOutcome(ctx, row, false, row.Purged, 0, row.Attempts+1)
		s.logger.InfoContext(ctx, "cdn purge walk finished revoking downloads at the edge",
			"job_id", row.ID.String(), "purged", row.Purged, "url_set_complete", row.UrlSetComplete)
		return
	}

	var paths []string
	batchComplete := true
	for _, id := range ids {
		facts, ferr := s.repo.ListVideoDownloadFacts(ctx, id)
		if ferr != nil {
			// One unreadable video is recorded as incompleteness rather than
			// aborting the page: the rest of the batch is still invalidated.
			batchComplete = false
			continue
		}
		paths = append(paths, downloadPaths(id, facts)...)
	}
	remaining, purged, lastErr := s.purgeAll(ctx, paths)
	if len(remaining) > 0 {
		batchComplete = false
		// Hand the failures the standard retry ladder as their own job. They
		// start at attemptsSpent=1 because this batch WAS an attempt.
		s.EnqueueRetry(ctx, remaining, true, 1)
		s.logger.WarnContext(ctx, "cdn purge walk batch had rejections; they were queued for retry",
			"job_id", row.ID.String(), "unpurged", len(remaining), "cause", purgeErrorSummary(lastErr, len(remaining)))
	}
	if err := s.repo.AdvanceCDNPurgeWalk(ctx, sqlcgen.AdvanceCDNPurgeWalkParams{
		ID:            row.ID,
		CursorVideoID: pgtype.UUID{Bytes: ids[len(ids)-1], Valid: true},
		Purged:        row.Purged + int32(purged),
		BatchComplete: batchComplete,
	}); err != nil {
		s.logger.WarnContext(ctx, "cdn purge walk progress could not be recorded; the batch will be repeated", "job_id", row.ID.String())
	}
}

func (s *Service) rescheduleWalk(ctx context.Context, row sqlcgen.ClaimDueCDNPurgeJobsRow, why string) {
	spent := row.Attempts + 1
	if int(spent) >= s.maxAttempts {
		if err := s.repo.FailCDNPurgeJob(ctx, sqlcgen.FailCDNPurgeJobParams{
			ID: row.ID, Urls: []byte("[]"), Purged: row.Purged, LastError: why,
		}); err == nil {
			s.auditJobOutcome(ctx, row, true, row.Purged, 0, spent)
			s.logger.ErrorContext(ctx, "cdn purge walk gave up; downloads may still be served from the edge for videos it did not reach",
				"job_id", row.ID.String(), "attempts", spent, "purged", row.Purged, "cause", why)
		}
		return
	}
	next := s.now().Add(retry.Backoff(int(spent), s.retryBase, s.retryMax))
	if err := s.repo.RescheduleCDNPurgeJob(ctx, sqlcgen.RescheduleCDNPurgeJobParams{
		ID: row.ID, Urls: []byte("[]"), Purged: row.Purged, NextAttemptAt: next, LastError: why,
	}); err != nil {
		s.logger.WarnContext(ctx, "cdn purge walk retry could not be scheduled", "job_id", row.ID.String())
	}
}

// PurgeReplacedAsset invalidates the URLs a video's poster or storyboard sprite
// was served at, after it was replaced in place.
//
// Both are the awkward case the rest of the purge seam does not have: their URL
// does not change when their bytes do, so a shared cache keeps answering with
// the old image. Everything else in a video's media set is either
// generation-addressed (the ladder, since migration 0136) or removed outright.
//
// kind is a video_files kind: "storyboard", "original" (a source replacement,
// whose two routes are unversioned although its storage key is not), and
// anything else is the poster — a silent no-op on an unexpected kind would be
// a purge that did not happen.
//
// replacedVersion is the version token of the poster that was DISPLACED, read
// by the caller before its write. The bare URL is always named; the displaced
// bytes' ?v= URL is named with it, because that is the entry a shared cache
// keeps longest and nothing can name it once the row has moved on.
func (s *Service) PurgeReplacedAsset(ctx context.Context, videoID uuid.UUID, kind, replacedVersion string) {
	s.PurgeDetached(ctx, ReplacedAssetPaths(videoID, kind, replacedVersion), true)
}

// ReplacedAssetPaths are the media route URLs of a replaced-in-place asset. It uses
// the same builders the request handlers do (internal/mediaroute) because an
// invalidation for a URL the routes do not serve would answer 404 at the edge,
// which internal/cdn counts as success — a takedown that reads as working in the
// log while the stale copy stays exactly where it is.
func ReplacedAssetPaths(videoID uuid.UUID, kind, replacedVersion string) []string {
	switch kind {
	case "storyboard":
		return []string{mediaroute.Video(videoID, "/storyboard.jpg")}
	case "original":
		// A source replacement. The new file sits at a new versioned key, but
		// both routes that serve it are unversioned, so the superseded source
		// is what the edge answers with until its entry expires.
		return mediaroute.VideoFileKindPaths(videoID, "original", "")
	}
	return mediaroute.VideoThumbnailPurgePaths(videoID, replacedVersion)
}

// PurgeDetached invalidates a small, already-known URL set immediately and
// persists whatever the edge refused, so the retry ladder finishes the job.
//
// It is the single-shot sibling of the queue: the caller is a hook fired inside
// a request (a poster or storyboard replacement), so the work is detached with
// context.WithoutCancel for the same reason media_purge.go detaches its fan-out
// — a purge is a fan-out of third-party HTTP calls, and holding an upload open
// for a slow edge would make the edge look like a broken API.
func (s *Service) PurgeDetached(ctx context.Context, paths []string, complete bool) {
	if s == nil || len(paths) == 0 {
		return
	}
	ctx = context.WithoutCancel(ctx)
	go s.PurgeNow(ctx, paths, complete)
}

// PurgeNow is PurgeDetached's synchronous body: one immediate pass, the
// counters, and a persisted retry for whatever was refused. It returns how many
// URLs the edge accepted.
func (s *Service) PurgeNow(ctx context.Context, paths []string, complete bool) int {
	if s == nil {
		return 0
	}
	paths = dedupe(paths)
	if len(paths) == 0 {
		return 0
	}
	remaining, purged, _ := s.purgeAll(ctx, paths)
	if s.record != nil {
		s.record(purged, len(remaining), complete)
	}
	if len(remaining) > 0 {
		// attemptsSpent=1: this pass WAS the first attempt, so the ladder
		// continues rather than restarting.
		//
		// On its OWN context. ctx bounds the edge calls, and the case that
		// needs this insert most is the one where the edge used that bound up:
		// an insert on the context that just expired fails, and since the
		// caller's change is already committed nothing re-derives the purge.
		qctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), enqueueTimeout)
		defer cancel()
		s.EnqueueRetry(qctx, remaining, complete, 1)
	}
	return purged
}

// enqueueTimeout bounds the one INSERT that persists what an immediate pass
// could not purge. Seconds, not the pass's budget: it is a single local write.
const enqueueTimeout = 15 * time.Second

// hookBreakerThreshold is how many CONSECUTIVE immediate passes the edge may
// refuse outright before a PurgeHook stops making them.
//
// WHY A BREAKER. Each refused URL costs up to one purge timeout, and a re-sync
// can replace thousands of posters in one run: against an edge that is down the
// run would spend hours on calls that all fail and all end in the queue anyway.
// WHY FIVE. One or two refusals are an ordinary blip the next call recovers
// from, and tripping on them would move a healthy run's purges behind the
// queue's slower drain; five in a row with not one URL accepted is an outage.
const hookBreakerThreshold = 5

// hookTimeout bounds one hook call once it no longer follows the run's context.
// A set this bounds is at most hookSyncMax URLs — two for a poster, up to a few
// hundred for a withdrawn video's ladder — so this is generous for a healthy
// edge and still ends. A variable only so a test can shorten it.
var hookTimeout = 2 * time.Minute

// hookSyncMax is the largest set the hook sweeps itself. A withdrawn video's
// set can now run to MaxVideoPurgePaths (the ladder's segments are named by
// listing), which one sequential pass inside hookTimeout could not finish — and
// the caller has already committed, so URLs not attempted when a killed run dies
// are never re-derived. A larger set goes straight to the durable queue, due at
// once, where a restart cannot lose it.
const hookSyncMax = 200

// MaxVideoPurgePaths is also the queue's per-job bound; a set built to the one
// must fit the other, or the enqueue would truncate what the cap admitted.
const _ = uint(maxJobPaths-MaxVideoPurgePaths) + uint(MaxVideoPurgePaths-maxJobPaths)

// PurgeHook is PurgeNow in the shape a writer outside the request path takes as
// an optional dependency (peertubeimport.Options.PurgeEdge). It is nil for a nil
// service and for one whose edge has no purge endpoint (WithEdgeAvailable), so
// "nothing can be purged" stays a nil hook and the writer skips the reads it
// would only make to build a URL set nobody purges.
//
// Synchronous on purpose: the caller is a batch worker, not a request, and one
// immediate pass per change is what keeps a re-sync of a whole catalogue from
// becoming one queue row per poster behind a drain that takes a job every tick.
//
// DETACHED FROM THE RUN'S CANCELLATION, like PurgeDetached. The caller fires
// this after its row change and its ledger entry are committed, so no later run
// re-derives the purge: a pass abandoned because the run was cancelled, with the
// retry insert abandoned on the same dead context, is a stale copy nothing will
// ever name again.
//
// ONE HOOK PER RUN. The breaker (hookBreakerThreshold) is state in the returned
// closure, so a new run starts by asking the edge again.
func (s *Service) PurgeHook() func(ctx context.Context, paths []string, complete bool) {
	if s == nil || (s.edgeAvailable != nil && !s.edgeAvailable()) {
		return nil
	}
	var (
		mu      sync.Mutex // image passes call the hook from several goroutines
		refused int
	)
	return func(ctx context.Context, paths []string, complete bool) {
		if paths = dedupe(paths); len(paths) == 0 {
			return
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), hookTimeout)
		defer cancel()
		mu.Lock()
		tripped := refused >= hookBreakerThreshold
		mu.Unlock()
		if tripped || len(paths) > hookSyncMax {
			// Tripped breaker, or a set too large to sweep here (hookSyncMax).
			// Due now, at attempt 0: the queue's first try is the first try.
			// Counted as not-yet-purged, like a refused pass, so the admin
			// counters do not go quiet exactly when the edge is down.
			if s.record != nil {
				s.record(0, len(paths), complete)
			}
			s.enqueueURLs(ctx, ReasonRetry, paths, complete, 0)
			return
		}
		purged := s.PurgeNow(ctx, paths, complete)
		mu.Lock()
		defer mu.Unlock()
		if purged > 0 {
			refused = 0
			return
		}
		if refused++; refused == hookBreakerThreshold {
			s.logger.WarnContext(ctx, "cdn purge: the edge refused every invalidation in a row; the rest of this run queues its purges instead of calling the edge",
				"consecutive_refusals", refused)
		}
	}
}

// purgeAll issues one purge per path and reports what did NOT land.
//
// Sequential and never short-circuiting, exactly like the immediate fan-out:
// purge APIs are rate-limited, a takedown is not latency-critical, and one
// object saying no tells you nothing about the next one.
func (s *Service) purgeAll(ctx context.Context, paths []string) (remaining []string, purged int, lastErr error) {
	for _, p := range paths {
		if err := s.purge(ctx, p); err != nil {
			remaining = append(remaining, p)
			lastErr = err
			continue
		}
		purged++
	}
	return remaining, purged, lastErr
}

// SweepFinished removes finished rows past their retention. Dead letters outlive
// successes because they are the ones that still need an operator.
func (s *Service) SweepFinished(ctx context.Context) (int, error) {
	if s == nil {
		return 0, nil
	}
	n, err := s.repo.DeleteFinishedCDNPurgeJobs(ctx, sqlcgen.DeleteFinishedCDNPurgeJobsParams{
		DoneTtlSeconds:   s.doneTTL.Seconds(),
		FailedTtlSeconds: s.failedTTL.Seconds(),
	})
	if err != nil {
		return 0, fmt.Errorf("cdnpurge: sweep: %w", err)
	}
	return int(n), nil
}

// Stats is the queue's operator-facing depth, read by GET /admin/system's
// cdn_purge block and by `vidra doctor`.
type Stats struct {
	// Pending is work still to do — invalidations the edge has not accepted.
	Pending int64
	// Running is claimed work. A walk spends most of its life here.
	Running int64
	// DeadLettered is jobs past the attempt cap. Each one is an edge still
	// serving something this instance has stopped serving.
	DeadLettered int64
	// OldestPendingAge is how long the oldest unfinished job has been waiting.
	// It is the staleness signal: a growing age means the edge is refusing.
	OldestPendingAge time.Duration
}

// Stats reads the queue depth. It returns a zero value and no error on a nil
// service, so the caller does not branch on "no CDN".
func (s *Service) Stats(ctx context.Context) (Stats, error) {
	if s == nil {
		return Stats{}, nil
	}
	row, err := s.repo.CDNPurgeJobStats(ctx)
	if err != nil {
		return Stats{}, fmt.Errorf("cdnpurge: stats: %w", err)
	}
	return Stats{
		Pending:          row.Pending,
		Running:          row.Running,
		DeadLettered:     row.Failed,
		OldestPendingAge: time.Duration(row.OldestPendingAgeSeconds) * time.Second,
	}, nil
}

// downloadPaths names every official-download URL one video exposes.
//
// It is the queue's copy of the question videoDownloadPurgeSnapshot asks per
// request, answered from one row instead of three service calls — and it uses
// the SAME path builders, which is the property that matters: an invalidation
// that named a URL the routes do not serve would answer 404 at the edge, which
// internal/cdn counts as success, and read as a working takedown in the log
// while the stale copy sat exactly where it was.
func downloadPaths(videoID uuid.UUID, f sqlcgen.ListVideoDownloadFactsRow) []string {
	var out []string
	if f.HasOriginal {
		out = append(out, mediaroute.Video(videoID, "/download/original"))
	}
	if f.HasWebm {
		out = append(out, mediaroute.Video(videoID, "/download/webm"))
	}
	if !f.HasPlaylist {
		// The derived download routes resolve through the finalized ladder, so
		// with no master key they 404 and the edge can hold nothing for them.
		return out
	}
	out = append(out, mediaroute.Video(videoID, "/download/audio"))
	for _, h := range f.RenditionHeights {
		if h <= 0 {
			continue
		}
		out = append(out,
			mediaroute.RenditionDownload(videoID, int(h), true),
			mediaroute.RenditionDownload(videoID, int(h), false))
	}
	return out
}

// VideoFacts is the three reads VideoPaths derives one video's URL set from.
// *sqlcgen.Queries satisfies it.
type VideoFacts interface {
	GetVideoFileByKind(ctx context.Context, arg sqlcgen.GetVideoFileByKindParams) (sqlcgen.VideoFile, error)
	ListVideoFiles(ctx context.Context, videoID uuid.UUID) ([]sqlcgen.VideoFile, error)
	ListVideoDownloadFacts(ctx context.Context, videoID uuid.UUID) (sqlcgen.ListVideoDownloadFactsRow, error)
}

// VideoPaths names every media URL of one video that ROWS can name: the file
// kinds a shared cache can hold and the official downloads.
//
// It is for a caller that withdraws a video from the public with no
// httpapi.Server to ask. The request path's own snapshot (httpapi's
// videoEdgePurgeSnapshot) names the same URLs through the same builders and then
// adds the ladder's children from a storage listing; that expansion is NOT made
// here, so complete is false whenever the video has a ladder — a short set that
// says so, never a takedown that reads as finished while the segments stay
// cached. A caller that can list the video's storage uses VideoPathsWithTree,
// which adds the expansion (hls_tree.go) and so can report complete.
//
// The caller applies the public+published fence; this function does not know
// what the video used to be.
func VideoPaths(ctx context.Context, q VideoFacts, videoID uuid.UUID) (paths []string, complete bool, err error) {
	for _, kind := range mediaroute.EdgeCacheableVideoFileKinds {
		f, ferr := q.GetVideoFileByKind(ctx, sqlcgen.GetVideoFileByKindParams{VideoID: videoID, Kind: kind})
		if errors.Is(ferr, pgx.ErrNoRows) || (ferr == nil && f.StorageKey == "") {
			continue
		}
		if ferr != nil {
			return nil, false, ferr
		}
		paths = append(paths, mediaroute.VideoFileKindPaths(videoID, kind, f.Sha256)...)
	}
	// A video can hold several poster rows; the edge may hold any one's ?v= URL.
	rows, err := q.ListVideoFiles(ctx, videoID)
	if err != nil {
		return nil, false, err
	}
	var sums []string
	for _, r := range rows {
		if r.Kind == "thumbnail" {
			sums = append(sums, r.Sha256)
		}
	}
	if versions := mediaroute.ThumbnailVersions(sums); len(versions) > 0 {
		paths = append(paths, mediaroute.VideoThumbnailPurgePathsAll(videoID, versions)...)
	}
	facts, err := q.ListVideoDownloadFacts(ctx, videoID)
	if err != nil {
		return nil, false, err
	}
	return dedupe(append(paths, downloadPaths(videoID, facts)...)), !facts.HasPlaylist, nil
}

// DownloadFacts is the one read DownloadPaths needs. *sqlcgen.Queries satisfies
// it.
type DownloadFacts interface {
	ListVideoDownloadFacts(ctx context.Context, videoID uuid.UUID) (sqlcgen.ListVideoDownloadFactsRow, error)
}

// DownloadPaths names every official-download URL one video exposes — the
// strictly smaller set the download gates control, so it is what a purge needs
// when downloads close on a video that stays public and watchable. Every path
// is a /download route: /original and /webm are playback routes the gate does
// not touch, and purging them would cold-start every viewer to enforce a gate
// that does not apply to them.
//
// It is the same builder VideoPaths and the queue use (downloadPaths), so the
// URLs cannot drift from the routes. For a caller with no httpapi.Server — the
// PeerTube importer's re-sync — that closes downloads from outside every
// handler. The caller applies the public+published fence.
func DownloadPaths(ctx context.Context, q DownloadFacts, videoID uuid.UUID) ([]string, error) {
	facts, err := q.ListVideoDownloadFacts(ctx, videoID)
	if err != nil {
		return nil, err
	}
	return dedupe(downloadPaths(videoID, facts)), nil
}

// DerivedFacts is the two reads a derived-asset purge needs. *sqlcgen.Queries
// satisfies it.
type DerivedFacts interface {
	ListVideoDownloadFacts(ctx context.Context, videoID uuid.UUID) (sqlcgen.ListVideoDownloadFactsRow, error)
	GetVideoByID(ctx context.Context, id uuid.UUID) (sqlcgen.GetVideoByIDRow, error)
}

// derivedTimeout bounds the after-half — two reads and one insert — on a
// context that has been detached from its caller.
const derivedTimeout = 10 * time.Second

// DerivedChange brackets a write that changes a video's DERIVED assets — the
// per-rendition and audio downloads and the WebM alternate — and purges the
// routes that serve them. Call it BEFORE the write; call what it returns AFTER.
//
// Those routes are unversioned (/download/hls/<height>, /download/audio, /webm,
// /download/webm) over objects every transcode regenerates, so a re-encode, an
// invalidation or a dead-lettered job changes their bytes — or removes them —
// under a URL the edge still holds. The ladder's own children are not in this
// set and do not need to be: they carry the generation's ?v= tag.
//
// IT IS TWO HALVES because neither moment can name the whole set. Before the
// write is the only time the superseded heights are still in the rows (a
// re-encode with a shorter ladder deletes them); after it is the only time the
// new ones exist. The UNION is purged: a height that disappeared answers 404
// at the origin while the edge keeps serving the old file.
//
// The fence — public and published — is read in the AFTER half, from the row as
// it stands then: a transcode runs for minutes and the video can change hands
// or visibility meanwhile. A video that is not public at that point either
// never was at the edge or left it through its own departure purge.
//
// THE PURGE IS QUEUED, NOT MADE. The caller is a transcode worker, and the
// moment it is most likely to be here is the one where it is draining for a
// shutdown: a goroutine started then is not a promise, and a sequential pass
// over a tall ladder against a slow edge would hold a worker slot for minutes.
// One insert, due at once, costs the queue's drain interval in latency and
// survives the process.
//
// A READ THAT FAILS IS NOT A REASON TO PURGE NOTHING. Whatever could not be
// enumerated is replaced by the routes any video may have (the WebM pair and
// the audio download), the job is recorded as an incomplete set, and the
// failure is logged with the video id.
//
// Nil-receiver safe and free without a CDN — and without an invalidation PATH,
// the gate PurgeHook applies: a CDN base URL with no purge endpoint is a
// supported install, and a row queued there can only climb the retry ladder to
// a dead letter. No read is made in either case.
func (s *Service) DerivedChange(ctx context.Context, q DerivedFacts, videoID uuid.UUID) func(context.Context) {
	if s == nil || q == nil || (s.edgeAvailable != nil && !s.edgeAvailable()) {
		return func(context.Context) {}
	}
	before, beforeErr := q.ListVideoDownloadFacts(ctx, videoID)
	if beforeErr != nil {
		s.logger.WarnContext(ctx, "cdn purge: derived assets could not be read before a transcode write; superseded renditions may stay at the edge",
			"video_id", videoID, "error", beforeErr.Error())
	}
	return func(ctx context.Context) {
		// Detached: the write this follows has already happened, and the
		// worker's context is cancelled at exactly the moment a shutdown
		// interrupts a drain.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), derivedTimeout)
		defer cancel()
		v, err := q.GetVideoByID(ctx, videoID)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && (v.Privacy != "public" || v.State != "published")) {
			return
		}
		// Any other read error purges anyway: a few calls for a video no edge
		// holds are cheaper than an hour of a superseded encode.
		if err != nil {
			s.logger.WarnContext(ctx, "cdn purge: video could not be read after a transcode write; purging its derived assets unfenced",
				"video_id", videoID, "error", err.Error())
		}
		after, afterErr := q.ListVideoDownloadFacts(ctx, videoID)
		if afterErr != nil {
			s.logger.WarnContext(ctx, "cdn purge: derived assets could not be read after a transcode write; purging the worst case",
				"video_id", videoID, "error", afterErr.Error())
			// Heights are the one thing that cannot be guessed; before's are
			// kept, and its playlist is assumed so they are named.
			after = sqlcgen.ListVideoDownloadFactsRow{HasWebm: true, HasPlaylist: true}
			before.HasPlaylist = true
		}
		if !s.enqueueURLs(ctx, ReasonDerivedChange, DerivedPaths(videoID, before, after), beforeErr == nil && afterErr == nil, 0) {
			// The generic line names no video, and this one has no request or
			// retry behind it to say which transcode lost its purge.
			s.logger.WarnContext(ctx, "cdn purge: derived assets were not queued for purge; the edge may serve a superseded encode until its cache expires",
				"video_id", videoID)
		}
	}
}

// DerivedPaths names the derived-asset routes of a video across one change:
// everything either set of facts could have put at the edge.
func DerivedPaths(videoID uuid.UUID, facts ...sqlcgen.ListVideoDownloadFactsRow) []string {
	var out []string
	for _, f := range facts {
		if f.HasWebm {
			out = append(out, mediaroute.VideoFileKindPaths(videoID, "webm", "")...)
		}
		// The original is not a derived asset: a transcode does not touch it,
		// and a source replacement purges it at the swap.
		f.HasOriginal, f.HasWebm = false, false
		out = append(out, downloadPaths(videoID, f)...)
	}
	return dedupe(out)
}

// decodePaths reads the jsonb URL list. A row this package cannot parse is
// treated as empty, which completes the job rather than retrying it forever:
// there is nothing left it could invalidate.
func decodePaths(blob []byte) []string {
	if len(blob) == 0 {
		return nil
	}
	var paths []string
	if err := json.Unmarshal(blob, &paths); err != nil {
		return nil
	}
	return dedupe(paths)
}

// dedupe drops empties and repeats, preserving order. One object is reachable at
// more than one route but a route is one edge entry, so a repeated path is a
// wasted third-party call.
func dedupe(paths []string) []string {
	seen := make(map[string]struct{}, len(paths))
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if p == "" {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	return out
}

// purgeErrorSummary turns the last rejection into the one sentence the queue
// stores and shows.
//
// internal/cdn has already stripped the request URL and the provider's response
// body out of its errors, so what arrives is a status or a transport cause —
// which is what an operator can act on anyway. The count is carried alongside
// because "3 of 18 URLs" and "18 of 18" are different incidents.
func purgeErrorSummary(err error, unpurged int) string {
	if err == nil {
		return fmt.Sprintf("%d urls were not invalidated", unpurged)
	}
	return fmt.Sprintf("%d urls were not invalidated: %s", unpurged, err.Error())
}
