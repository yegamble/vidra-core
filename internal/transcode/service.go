// Package transcode runs the HLS transcoding pipeline around a durable
// PostgreSQL job queue (migration 0039, mirroring federation_deliveries): the
// publish transition enqueues a job best-effort, an in-process worker claims
// due jobs, runs the ffmpeg-backed transcoder (internal/media.HLSTranscoder),
// stores the resulting renditions + playlists, and marks the video's streaming
// playlist ready. Failures retry with exponential backoff and dead-letter
// after a bounded number of attempts. It is HTTP-agnostic and testable with a
// fake repository + transcoder.
package transcode

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/jobtrace"
	"github.com/vidra/vidra-core/internal/lease"
	"github.com/vidra/vidra-core/internal/media"
	"github.com/vidra/vidra-core/internal/retry"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
	"github.com/vidra/vidra-core/internal/workerpool"
)

const (
	// maxAttempts is how many times a job is tried before it is dead-lettered
	// (state 'failed').
	maxAttempts = 5
	// baseBackoff is the first retry delay; it doubles each attempt.
	baseBackoff = time.Minute
	// maxBackoff caps the exponential backoff.
	maxBackoff = time.Hour
	// maxLastErrorLen bounds the stored last_error string.
	maxLastErrorLen = 500
	// defaultBookkeepingTimeout bounds the queue-state writes that follow a job
	// (see DrainJobs). They deliberately outlive the request/worker cancellation
	// that ended the job, so they need a deadline of their own — otherwise a
	// wedged database would hold shutdown open indefinitely. It must stay
	// comfortably under HTTP_SHUTDOWN_TIMEOUT (20s) so a clean SIGTERM still
	// drains.
	//
	// It is a BUDGET FOR THE WRITES, not for the job: the clock starts when the
	// transcode is already over. Starting it any earlier would make it a cap on
	// the transcode itself, which is what the >10s stuck-row bug was.
	defaultBookkeepingTimeout = 10 * time.Second
)

const (
	TargetAll      = "all"
	TargetHLS      = "hls"
	TargetWebVideo = "web_video"
)

// Playlist states persisted on streaming_playlists.
const (
	PlaylistReady  = "ready"
	PlaylistFailed = "failed"
)

// Scratch-space admission control.
//
// A transcode writes several times its source into the scratch volume before
// anything is uploaded. On the single-disk deployment this ships as, that volume
// shares a filesystem with the Postgres data directory — so a transcode that
// fills the disk does not merely fail its own job, it stops the database
// accepting writes and takes the instance down. Claiming work the disk cannot
// hold is therefore not a job-level problem; it is how a busy instance kills
// itself.
//
// Two guards, because they catch different failures:
//
//   - a FLOOR below which no job is claimed at all, which stops a nearly-full
//     disk from being finished off by routine work;
//   - a PER-JOB estimate, which stops one unusually large source from
//     overrunning a disk that looked fine.
const (
	// DefaultMinFreeScratchBytes is the floor. It is deliberately generous: the
	// cost of deferring a transcode for a tick is minutes, and the cost of
	// filling the disk is the whole instance.
	DefaultMinFreeScratchBytes uint64 = 10 << 30 // 10 GiB

	// scratchMultiple is how much scratch one job is assumed to need relative to
	// its source. Measured peak after the decode-once/incremental-upload work is
	// roughly 1.8x for a typical camera or screen-recording source; 3x leaves
	// room for concurrent jobs and for sources that compress unusually well.
	//
	// It is a heuristic and it has a known blind spot: the HLS ladder's bitrates
	// are FIXED, so a very low-bitrate source (a mostly-static 30-minute
	// screencast, say) can produce a ladder several times its own size and slip
	// past this estimate. The floor above is what actually protects the disk in
	// that case, which is why both exist.
	scratchMultiple = 3

	// scratchRetryDelay is how long a job deferred for space waits. Long enough
	// that a full disk is not re-checked in a tight loop, short enough that
	// freeing space brings the queue back within a few minutes.
	scratchRetryDelay = 5 * time.Minute

	// QueueName is this queue's name in the operational projection (job_runs.queue),
	// which is also the source table's name. It is the key every jobtrace stamp
	// is made under, so the projection and the queue can never drift apart.
	QueueName = "transcode_jobs"
)

// Repository is the data access the transcode service needs. *sqlcgen.Queries
// satisfies it directly; tests substitute an in-memory fake.
type Repository interface {
	EnqueueTranscodeJob(ctx context.Context, arg sqlcgen.EnqueueTranscodeJobParams) error
	ClaimDueTranscodeJobs(ctx context.Context, limit int32) ([]sqlcgen.ClaimDueTranscodeJobsRow, error)
	CompleteTranscodeJob(ctx context.Context, id uuid.UUID) error
	RescheduleTranscodeJob(ctx context.Context, arg sqlcgen.RescheduleTranscodeJobParams) error
	DeferTranscodeJob(ctx context.Context, arg sqlcgen.DeferTranscodeJobParams) error
	RenewTranscodeJobLease(ctx context.Context, id uuid.UUID) error
	FailTranscodeJob(ctx context.Context, arg sqlcgen.FailTranscodeJobParams) error
	HasLiveTranscodeJob(ctx context.Context, videoID uuid.UUID) (bool, error)
	GetLiveTranscodeJobID(ctx context.Context, videoID uuid.UUID) (uuid.UUID, error)
	UpsertStreamingPlaylist(ctx context.Context, arg sqlcgen.UpsertStreamingPlaylistParams) (sqlcgen.StreamingPlaylist, error)
	MarkStreamingPlaylistFailed(ctx context.Context, videoID uuid.UUID) error
	GetStreamingPlaylist(ctx context.Context, videoID uuid.UUID) (sqlcgen.StreamingPlaylist, error)
	DeleteStreamingPlaylist(ctx context.Context, videoID uuid.UUID) error
	CreateVideoRendition(ctx context.Context, arg sqlcgen.CreateVideoRenditionParams) (sqlcgen.VideoRendition, error)
	DeleteVideoRenditions(ctx context.Context, videoID uuid.UUID) error
	ListVideoRenditions(ctx context.Context, videoID uuid.UUID) ([]sqlcgen.VideoRendition, error)
	CreateVideoFile(ctx context.Context, arg sqlcgen.CreateVideoFileParams) (sqlcgen.VideoFile, error)
	DeleteVideoFilesByVideoAndKind(ctx context.Context, arg sqlcgen.DeleteVideoFilesByVideoAndKindParams) error
	// The transcode generation (migration 0136): bumped once per enqueue, read
	// once per run. See EnqueueTarget and runTarget for why those are the two
	// moments and not one.
	BumpVideoTranscodeGeneration(ctx context.Context, videoID uuid.UUID) (int32, error)
	GetVideoTranscodeGeneration(ctx context.Context, videoID uuid.UUID) (int32, error)
}

// Transcoder produces the HLS ladder for a stored original. It is the seam the
// worker runs jobs through — media.HLSTranscoder in production, a fake in tests.
type Transcoder interface {
	Transcode(ctx context.Context, videoID uuid.UUID, sourceKey string) (media.HLSResult, error)
}

// TargetTranscoder is implemented by the production media transcoder. It lets
// manual operator actions rebuild HLS and Web Video outputs independently and
// reports one progress stream per resolution. The narrow Transcoder interface
// remains for test doubles and backwards-compatible adapters.
//
// Probe is separate from the two encode methods so a job running both targets
// reads the source's metadata ONCE and hands it to each. On a backend with no
// local paths (S3) a probe streams the whole source to a temp file, so the
// previous shape — where each target probed independently — spent two full
// source downloads answering the same question.
type TargetTranscoder interface {
	Probe(ctx context.Context, sourceKey string) (media.Metadata, error)
	// generation is videos.transcode_generation — the output address of THIS
	// run (migration 0136), so no two runs of the same source share a prefix.
	TranscodeHLS(ctx context.Context, videoID uuid.UUID, sourceKey string, generation int, md media.Metadata, progress media.ProgressFunc) (media.HLSResult, error)
	TranscodeWebVideos(ctx context.Context, videoID uuid.UUID, sourceKey string, generation int, md media.Metadata, progress media.ProgressFunc) ([]media.WebVideoResult, error)
	// TranscodeAll is the FULL job, and it is one method rather than a call to
	// each of the two above because running them independently is what made a
	// target='all' job decode its source three times. The progressive MP4s are
	// derived from the streaming tree's own per-rung downloads, which exist only
	// on local scratch inside the packaging window — so the saving is available
	// exactly when the two run together, and not otherwise.
	TranscodeAll(ctx context.Context, videoID uuid.UUID, sourceKey string, generation int, md media.Metadata, progress media.ProgressFunc) (media.HLSResult, []media.WebVideoResult, error)
}

type stepRepository interface {
	UpsertTranscodeStep(ctx context.Context, arg sqlcgen.UpsertTranscodeStepParams) error
}

// sizeRepository is the optional source-size lookup the per-job scratch estimate
// needs. *sqlcgen.Queries satisfies it; a fake that does not simply means the
// per-job estimate is skipped and only the free-space floor applies.
type sizeRepository interface {
	GetVideoFileSizeByStorageKey(ctx context.Context, storageKey string) (int64, error)
}

// durationRepository is the fill-only duration write (G6). *sqlcgen.Queries
// satisfies it; a fake that does not simply records no duration.
type durationRepository interface {
	FillVideoDurationIfUnknown(ctx context.Context, arg sqlcgen.FillVideoDurationIfUnknownParams) (int64, error)
}

// The production repository must keep satisfying the optional interface: a
// type assertion that quietly fails would switch the feature off unseen.
var _ durationRepository = (*sqlcgen.Queries)(nil)

type targetRunError struct {
	target string
	err    error
}

func (e *targetRunError) Error() string { return e.err.Error() }
func (e *targetRunError) Unwrap() error { return e.err }

// ErrNoTranscoder means DrainJobs was called on a read-only service (no
// Transcoder wired) — the worker should not be running in that configuration.
var ErrNoTranscoder = errors.New("transcode: no transcoder configured")

// Service holds the transcoding pipeline logic. transcoder may be nil for a
// read-only service (playlist/rendition lookups for serving); Enqueue and the
// lookups work regardless.
type Service struct {
	repo       Repository
	transcoder Transcoder
	onComplete func(ctx context.Context, videoID uuid.UUID)
	onFail     func(ctx context.Context, videoID uuid.UUID)
	// onDerivedChange brackets every write that changes what the unversioned
	// derived routes serve (see WithDerivedChangeHook). nil = no bracket.
	onDerivedChange func(ctx context.Context, videoID uuid.UUID) func(context.Context)
	// enabledFn is the runtime transcoding_enabled gate (config-parity W10),
	// consulted at BOTH job enqueue and worker pickup — never at construction
	// (the boot-baked-worker gotcha: the worker is always wired so a runtime
	// re-enable needs no restart). nil = enabled.
	enabledFn func() bool
	// concurrencyFn is the runtime transcoding_concurrency value, resolved per
	// DrainJobs call (per worker tick) so a change applies without a restart.
	// nil = 1 (the pre-W10 sequential behavior).
	concurrencyFn func() int64
	// scratchFn reports free bytes on the transcode scratch filesystem. nil
	// disables admission control entirely (the pre-guard behaviour), which is
	// what tests and the read-only service get.
	scratchFn func() (uint64, error)
	// minFreeScratch is the floor below which no job is claimed.
	minFreeScratch uint64
	// storageWritableFn reports whether the object store will currently accept a
	// write, and the class of refusal when it will not (see
	// internal/storage.WriteHealth). nil = always writable, which is what every
	// test and the read-only service get.
	storageWritableFn func() (bool, string)
	// trace stamps the operational projection with the request that caused a
	// job and the process running it, and writes the worker's failure log line.
	// nil is the pre-A17 behaviour: the job still runs, its run detail just
	// shows em-dashes where the ids belong. Every method on a nil recorder is a
	// no-op, so no test or embedder has to wire one.
	trace *jobtrace.Recorder
	// bookkeepingTimeout overrides defaultBookkeepingTimeout. Zero means the
	// default; it exists so tests can shrink the budget to milliseconds instead
	// of running a ten-second transcode to exercise the boundary.
	bookkeepingTimeout time.Duration
}

// bookkeepingCtx returns the detached, bounded context for ONE burst of
// queue-state writes.
//
// Two properties, both load-bearing:
//
//   - DETACHED from cancellation, because these writes run precisely when the
//     worker's context is being cancelled (SIGTERM mid-job). Writing the outcome
//     through a cancelled context fails, and a row whose outcome was never
//     written stays 'running' until the lease sweep — which the partial unique
//     index treats as a live job (no re-enqueue, permanent 409 on admin
//     re-transcode and on video replace).
//
//   - BOUNDED, so a wedged database cannot hold shutdown open indefinitely.
//
// Call it immediately before the writes it covers, never before the work that
// precedes them: the deadline is wall-clock, so a context built before a
// minutes-long transcode is already dead by the time there is an outcome to
// record.
func (s *Service) bookkeepingCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	d := s.bookkeepingTimeout
	if d <= 0 {
		d = defaultBookkeepingTimeout
	}
	return context.WithTimeout(context.WithoutCancel(ctx), d)
}

// Option configures the transcode service.
type Option func(*Service)

// WithCompletionHook registers a best-effort callback fired after a transcode job
// completes successfully (the video's HLS tree + VP9/WebM alternate are now
// stored). The IPFS mirror uses it to add+pin the finalized HLS directory (fix_plan
// P19.4). The hook runs inline on the worker goroutine; it must not block and its
// failures must not fail the job (the transcode already succeeded).
func WithCompletionHook(fn func(ctx context.Context, videoID uuid.UUID)) Option {
	return func(s *Service) { s.onComplete = fn }
}

// WithDerivedChangeHook registers a two-phase bracket around every write that
// changes a video's derived assets — Invalidate, a stored ladder, and the
// dead-letter that blanks a serving one: fn is called BEFORE the write and the
// function it returns is called AFTER it, whether or not the write succeeded
// (a write that failed halfway has still deleted rows).
//
// It exists for CDN invalidation. The per-rendition and audio downloads and the
// WebM alternate are served from URLs that do not change when a transcode
// regenerates them, so a shared cache keeps answering with the previous encode.
// It is two-phase because the caller needs the rendition heights as they stood
// before the write — a shorter ladder deletes the rows that named the rest —
// and it is NOT the completion hook because that fires once per finished job:
// Invalidate finishes no job, and a job that dies between its two stores has
// changed the ladder without completing.
//
// Runs inline; fn and its result must not block.
func WithDerivedChangeHook(fn func(ctx context.Context, videoID uuid.UUID) func(context.Context)) Option {
	return func(s *Service) { s.onDerivedChange = fn }
}

// derivedChange runs write inside the derived-change bracket.
func (s *Service) derivedChange(ctx context.Context, videoID uuid.UUID, write func() error) error {
	if s.onDerivedChange == nil {
		return write()
	}
	// Deferred so the after-half runs however write leaves, a panic included.
	if after := s.onDerivedChange(ctx, videoID); after != nil {
		defer after(ctx)
	}
	return write()
}

// WithFailureHook registers a best-effort callback fired after a transcode job is
// permanently dead-lettered (state 'failed' after maxAttempts). The
// publish-after-transcode hold uses it to release a held video even when its
// transcode never completes — a video hidden forever is worse than one served
// from its (playable) original. Runs inline on the worker goroutine; it must not
// block and its failures must not affect the queue.
func WithFailureHook(fn func(ctx context.Context, videoID uuid.UUID)) Option {
	return func(s *Service) { s.onFail = fn }
}

// WithEnabledFunc wires the runtime transcoding_enabled gate (config-parity
// W10). f is consulted per Enqueue and per DrainJobs call — the worker itself
// stays constructed and ticking, so an admin can flip transcoding on/off
// without a restart. While off, Enqueue is a silent no-op (the upload stays
// playable via the retained original, served progressively) and the worker
// claims nothing (pending jobs wait, they are not failed).
func WithEnabledFunc(f func() bool) Option {
	return func(s *Service) { s.enabledFn = f }
}

// WithConcurrencyFunc wires the runtime transcoding_concurrency value
// (config-parity W10). f is resolved once per DrainJobs call (per worker
// tick), clamped to [1, workerpool.MaxConcurrency]; running jobs keep the
// parallelism they started with.
func WithConcurrencyFunc(f func() int64) Option {
	return func(s *Service) { s.concurrencyFn = f }
}

// WithScratchGuard wires scratch-space admission control. free reports the
// remaining bytes on the filesystem the transcoder writes to (see
// internal/diskspace); minFree is the floor below which the worker claims
// nothing. A zero minFree falls back to DefaultMinFreeScratchBytes; a nil free
// leaves admission control off.
// WithJobTrace wires the operational-projection recorder (A17). Without it the
// queue behaves exactly as it did; with it, every run this service enqueues
// carries the originating request's ids, every job it claims names this process
// as its worker, and every failure and dead-letter writes one greppable line.
func WithJobTrace(r *jobtrace.Recorder) Option {
	return func(s *Service) { s.trace = r }
}

// WithStorageWriteGate wires the object store's write verdict into job
// admission. f reports whether the store will accept a write and, when it will
// not, the class of refusal.
//
// It is the scratch floor's rule applied to the OTHER destination a transcode
// writes to. A job claimed against a store that refuses writes runs the whole
// encode — minutes of CPU — and then fails on the first PUT, burning one of the
// job's five attempts on a condition that has nothing to do with the video; five
// ticks of a revoked key dead-letter it permanently. Deferring instead leaves
// the jobs pending, so restoring the key drains them with no operator action, in
// exactly the shape A24 watched a raised bucket quota drain a queue.
func WithStorageWriteGate(f func() (bool, string)) Option {
	return func(s *Service) { s.storageWritableFn = f }
}

func WithScratchGuard(free func() (uint64, error), minFree uint64) Option {
	return func(s *Service) {
		s.scratchFn = free
		if minFree == 0 {
			minFree = DefaultMinFreeScratchBytes
		}
		s.minFreeScratch = minFree
	}
}

// Enabled reports the effective runtime transcoding gate (true when no
// provider is wired — the pre-W10 behavior).
func (s *Service) Enabled() bool {
	return s.enabledFn == nil || s.enabledFn()
}

// Capable reports whether this service can actually run jobs (a transcoder is
// wired — ffmpeg/ffprobe present at boot). The GET /instance features block
// ANDs it with the runtime setting so clients see EFFECTIVE availability.
func (s *Service) Capable() bool { return s.transcoder != nil }

// Concurrency is the effective worker parallelism for the next drain, clamped
// to [1, workerpool.MaxConcurrency] (1 when no provider is wired).
func (s *Service) Concurrency() int {
	if s.concurrencyFn == nil {
		return 1
	}
	return workerpool.Clamp(s.concurrencyFn())
}

// NewService builds the transcode service. transcoder may be nil when only the
// read side (playlist/rendition lookups) is needed.
func NewService(repo Repository, transcoder Transcoder, opts ...Option) *Service {
	s := &Service{repo: repo, transcoder: transcoder}
	for _, o := range opts {
		o(s)
	}
	return s
}

// Enqueue queues a transcode job for a video's stored original. Idempotent per
// live job: while a pending/running job exists for the video, re-enqueueing is
// a no-op (partial unique index + ON CONFLICT DO NOTHING). While the runtime
// transcoding_enabled gate is off, Enqueue is a silent no-op: no job row is
// written and the publish proceeds — the video stays playable via the retained
// original (progressive Range serving), matching the pre-existing
// transcoding-disabled behavior.
func (s *Service) Enqueue(ctx context.Context, videoID uuid.UUID, sourceKey string) error {
	_, err := s.EnqueueTarget(ctx, videoID, sourceKey, TargetAll)
	return err
}

// EnqueueTarget queues a full initial transcode or one operator-requested
// output class. sourceKey must be the video's retained original key; callers
// never derive it from an HLS/Web Video output, preventing generational quality
// loss on repeated manual runs.
// It returns the operational RUN id for the queued job (uuid.Nil when tracing is
// not wired, or when the run could not be resolved), so the caller's audit
// envelope can link job_id forward to the work it started.
func (s *Service) EnqueueTarget(ctx context.Context, videoID uuid.UUID, sourceKey, target string) (uuid.UUID, error) {
	if !s.Enabled() {
		return uuid.Nil, nil
	}
	if target != TargetAll && target != TargetHLS && target != TargetWebVideo {
		return uuid.Nil, errors.New("transcode: invalid target")
	}
	if err := s.repo.EnqueueTranscodeJob(ctx, sqlcgen.EnqueueTranscodeJobParams{
		VideoID:       videoID,
		SourceKey:     sourceKey,
		TranscodeType: target,
	}); err != nil {
		return uuid.Nil, err
	}
	// MINT THIS RUN'S OUTPUT ADDRESS (migration 0136). One increment per
	// enqueue is what makes every transcode generation-addressed: a re-run of
	// an unchanged source used to derive its prefix from the source key, stay at
	// version 0 and overwrite the same objects in place, which A32/A33 measured
	// a cache serving stale afterwards.
	//
	// AFTER the insert, not before, so a failed enqueue does not burn a number
	// — the counter is monotonic and a skipped value is harmless, but spending
	// one for work that never queued is a directory name nothing will ever
	// write. And a failure HERE is not a failed enqueue: the job is already
	// durable and will run, at the generation the row already holds, which is
	// the previous run's if this is a re-run. That is exactly the pre-0136
	// behaviour — an in-place overwrite with a warning — so it degrades to the
	// old failure mode rather than to a lost job.
	if _, err := s.repo.BumpVideoTranscodeGeneration(ctx, videoID); err != nil {
		slog.WarnContext(ctx, "transcode: generation not advanced; this run may overwrite the previous generation's objects in place",
			"video_id", videoID.String(), "error", err)
	}
	// The insert is ON CONFLICT DO NOTHING (one live job per video), so it
	// cannot return the row's id without changing that idempotency. A separate
	// lookup keeps the hot insert exactly as it was and answers for both the
	// row just created and the live one an idempotent call collided with —
	// which is the right answer either way: that IS the job this request asked
	// for. Best effort: a job must never fail to enqueue because its projection
	// could not be labelled.
	return s.stampEnqueue(ctx, videoID), nil
}

// stampEnqueue carries the originating request's ids onto the run the AFTER
// trigger has just projected, and reports that run's id.
func (s *Service) stampEnqueue(ctx context.Context, videoID uuid.UUID) uuid.UUID {
	if s.trace == nil {
		return uuid.Nil
	}
	jobID, err := s.repo.GetLiveTranscodeJobID(ctx, videoID)
	if err != nil || jobID == uuid.Nil {
		return uuid.Nil
	}
	return s.trace.Enqueued(ctx, QueueName, jobID.String(), jobtrace.ActorFromContext(ctx))
}

// HasLiveJob reports whether a pending/running transcode job exists for the
// video. The replacement flow (config-parity W14) refuses to start while one
// does: Enqueue is idempotent per live job, so a replacement accepted now
// would never be transcoded. Errors are reported as busy (fail-safe: the
// caller answers 409 and the client retries).
func (s *Service) HasLiveJob(ctx context.Context, videoID uuid.UUID) bool {
	live, err := s.repo.HasLiveTranscodeJob(ctx, videoID)
	return err != nil || live
}

// LiveJob is HasLiveJob with the lookup error surfaced, so callers choose their
// own failure posture. HasLiveJob's fail-busy default is right for ADMISSION
// decisions (refuse a replacement, enter a hold) but wrong for RELEASE
// decisions: treating a transient DB error at last-job completion as "still
// busy" would suppress a publish-after-transcode release until the stuck
// sweeper. Release call sites treat "undetermined" as releasable instead — the
// state-guarded release CAS makes an over-eager attempt harmless.
func (s *Service) LiveJob(ctx context.Context, videoID uuid.UUID) (bool, error) {
	return s.repo.HasLiveTranscodeJob(ctx, videoID)
}

// Invalidate drops a video's streaming playlist + derivative rows (config-
// parity W14): when a source replacement lands while transcoding is
// unavailable, old HLS and progressive Web Videos must stop serving the
// superseded content. Playback falls back to the new original; the orphaned
// generation's blobs are mediagc's to collect.
//
// The derived download routes and the WebM alternate stop existing here, under
// URLs an edge may hold, so the deletes run inside the derived-change bracket.
func (s *Service) Invalidate(ctx context.Context, videoID uuid.UUID) error {
	return s.derivedChange(ctx, videoID, func() error { return s.invalidate(ctx, videoID) })
}

func (s *Service) invalidate(ctx context.Context, videoID uuid.UUID) error {
	if err := s.repo.DeleteVideoRenditions(ctx, videoID); err != nil {
		return err
	}
	for _, kind := range []string{"rendition", "webm"} {
		if err := s.repo.DeleteVideoFilesByVideoAndKind(ctx, sqlcgen.DeleteVideoFilesByVideoAndKindParams{
			VideoID: videoID,
			Kind:    kind,
		}); err != nil {
			return err
		}
	}
	return s.repo.DeleteStreamingPlaylist(ctx, videoID)
}

// DrainJobs claims up to limit due jobs and runs each through the transcoder:
// on success the video's renditions are replaced, its streaming playlist is
// marked ready, and the job completes; on failure the job is rescheduled with
// exponential backoff, or dead-lettered (and the playlist marked failed) after
// maxAttempts. Returns the number completed. Only the claim-query error is
// returned — per-job failures are persisted in the queue, not surfaced.
// Intended to be called on a ticker by a single worker goroutine; the claimed
// batch runs on a bounded pool sized by the runtime transcoding_concurrency
// value, resolved per call (config-parity W10), so an admin change applies on
// the next tick without a restart. While the runtime transcoding_enabled gate
// is off, nothing is claimed (pending jobs wait; they are not failed).
func (s *Service) DrainJobs(ctx context.Context, limit int) (int, error) {
	if s.transcoder == nil {
		return 0, ErrNoTranscoder
	}
	workers := s.Concurrency()
	done := 0
	for remaining := limit; remaining > 0; {
		slots := min(workers, remaining)
		claimed, completed, err := s.drainAvailable(ctx, slots)
		done += completed
		if err != nil || claimed < slots {
			return done, err
		}
		remaining -= claimed
	}
	return done, nil
}

// Claim only jobs that have a worker ready to renew their lease. An encode
// can run longer than the lease of any job waiting behind it in a local queue.
func (s *Service) drainAvailable(ctx context.Context, slots int) (claimed, completed int, err error) {
	if !s.Enabled() {
		return 0, 0, nil
	}
	// Scratch floor: below it, claim nothing. Checked BEFORE the claim so a
	// nearly-full disk leaves jobs in 'pending' where the next tick (or an
	// operator freeing space) picks them up, rather than flipping them to
	// 'running' and then failing them for a condition that has nothing to do
	// with the job.
	free, freeKnown := s.freeScratch(ctx)
	if freeKnown && free < s.minFreeScratch {
		slog.WarnContext(ctx, "transcode: deferring all jobs, scratch space below the floor",
			"free_bytes", free, "min_free_bytes", s.minFreeScratch)
		return 0, 0, nil
	}
	// Storage floor, same rule as the scratch floor above and for the same
	// reason: a destination that will not take the output makes every claim a
	// wasted encode and a spent attempt. Checked BEFORE the claim so the jobs
	// stay 'pending' and drain themselves once the store accepts writes again.
	if s.storageWritableFn != nil {
		if writable, class := s.storageWritableFn(); !writable {
			slog.WarnContext(ctx, "transcode: deferring all jobs, the object store is not accepting writes",
				"class", class)
			return 0, 0, nil
		}
	}
	rows, err := s.repo.ClaimDueTranscodeJobs(ctx, int32(slots))
	if err != nil {
		return 0, 0, err
	}
	var (
		mu   sync.Mutex
		done int
	)
	workerpool.Run(slots, len(rows), func(i int) {
		row := rows[i]
		// Every queue-state write below runs under its OWN bookkeeping context,
		// built immediately before it (see bookkeepingCtx). One context shared
		// across the whole job would start its clock before the transcode, and a
		// ten-second budget spent on a minutes-long encode leaves nothing to write
		// the outcome with — the row then stays 'running' until the lease sweep.

		// Per-job estimate. A job whose source will not fit is DEFERRED, not
		// failed and not rescheduled: the disk is a host condition with nothing
		// to do with this video, so it must not consume the video's retry budget
		// (five full-disk ticks would otherwise dead-letter it permanently).
		if freeKnown && !s.scratchFits(ctx, row.SourceKey, free) {
			deferCtx, cancelDefer := s.bookkeepingCtx(ctx)
			defer cancelDefer()
			if derr := s.repo.DeferTranscodeJob(deferCtx, sqlcgen.DeferTranscodeJobParams{
				ID:            row.ID,
				NextAttemptAt: time.Now().UTC().Add(scratchRetryDelay),
				LastError:     "deferred: not enough scratch space for this source",
			}); derr != nil {
				slog.ErrorContext(ctx, "transcode: could not defer the job; it stays 'running' until the lease sweep",
					"job_id", row.ID, "video_id", row.VideoID, "error", derr.Error())
			}
			return
		}
		// Keep the claim alive for as long as this worker is actually working.
		// A transcode routinely outlives one lease, and without renewal the
		// recovery sweep would hand the same video to a second worker writing
		// the same output prefix.
		// The projection learns who owns this run and until when, using the
		// lease the CLAIM already wrote (now + lease.Duration) rather than a
		// second copy of the number. Before this, job_runs.worker_id was empty
		// on every row ever written and the admin jobs table's WORKER column
		// was a dash.
		sourceID := row.ID.String()
		s.trace.Claimed(ctx, QueueName, sourceID, time.Now().UTC().Add(lease.Duration))
		stopLease := lease.Keep(ctx, lease.DefaultInterval, "transcode_job", func(c context.Context) error {
			if err := s.repo.RenewTranscodeJobLease(c, row.ID); err != nil {
				return err
			}
			// A renewal IS the worker saying it is alive; the run detail's
			// Heartbeat field is the place that says so.
			s.trace.Beat(c, QueueName, sourceID, time.Now().UTC().Add(lease.Duration))
			return nil
		})
		err := s.runTarget(ctx, row)
		stopLease()
		if err != nil {
			// recordFailure builds its own budget per write burst.
			s.recordFailure(ctx, row, err)
			return
		}
		bookkeeping, cancelBookkeeping := s.bookkeepingCtx(ctx)
		defer cancelBookkeeping()
		// A completion write that fails is exactly the symptom an operator sees
		// half an hour later — a finished transcode whose job row is still
		// 'running', blocking re-enqueue and 409-ing admin re-transcode. It must
		// not be swallowed.
		if cerr := s.repo.CompleteTranscodeJob(bookkeeping, row.ID); cerr != nil {
			slog.ErrorContext(ctx, "transcode: job finished but could not be marked done; the row stays 'running' until the lease sweep",
				"job_id", row.ID, "video_id", row.VideoID, "error", cerr.Error())
		}
		// Best-effort completion hook (IPFS mirror HLS-tree pin, P19.4). A hook
		// failure must never fail the job — the transcode already succeeded.
		//
		// It runs under the RUN's context, not the worker's bare one: this hook
		// publishes the video and fans a federation Update out to every remote
		// follower, and until it did, all of those deliveries recorded an empty
		// request id on both the queue row and its projected run — the
		// rehearsal's finding (d), and A17's complaint about six other queues
		// arriving here by a different road. RunContext reads the originating
		// request back off the run this worker is executing, so the whole chain
		// carries one correlation id.
		if s.onComplete != nil {
			s.onComplete(s.trace.RunContext(ctx, QueueName, sourceID), row.VideoID)
		}
		mu.Lock()
		done++
		mu.Unlock()
	})
	return len(rows), done, nil
}

// progressWriteStep is how many whole percent one rung must advance before its
// progress is written to the database again.
//
// Five is chosen against the thing on the other end of the callback rather than
// against the UI: it turns ~100 synchronous round-trips per rung per pass into
// ~20, while still keeping a progress bar that visibly moves. Every transition an
// operator actually reads — a rung appearing, a state change, a stage change, a
// terminal 100 — is exempt from the step and always written (see admit).
const progressWriteStep = 5

// stepProgressKey identifies one rung's execution row: the operational
// projection is keyed per (format, resolution), so each is throttled on its own
// counter. A shared counter would swallow the start of every rung after the
// first, since a new rung opens at 0 while the previous one sits near 100.
type stepProgressKey struct {
	format string
	height int
	width  int
}

// stepProgressMark is the last state PERSISTED for a rung — not the last state
// reported. The gap between the two is the point.
type stepProgressMark struct {
	state   string
	stage   string
	percent int
}

// stepProgressThrottle decides which of the media layer's per-percent progress
// callbacks reach the database.
//
// WHY THIS EXISTS: the callback is invoked synchronously from the goroutine
// scanning ffmpeg's -progress pipe (media.runFFmpegWithProgress), once per whole
// percent, for every rung in the ladder. Writing from inside it means the encode
// pipe stops being read for the duration of a database round-trip — so database
// latency BACK-PRESSURES THE ENCODER: ffmpeg blocks on a full stdout pipe while
// the write completes. A four-rung ladder at one write per percent is ~400
// round-trips per pass, each one a stall, and each one also fires the 0094
// trigger that appends a job_events row — roughly a thousand rows of history per
// video to record a number that only ever goes up.
//
// Throttling here rather than in internal/media keeps the media layer's
// per-percent callback contract intact for every other consumer; this is the
// only consumer that writes.
type stepProgressThrottle struct {
	mu   sync.Mutex
	last map[stepProgressKey]stepProgressMark
}

func newStepProgressThrottle() *stepProgressThrottle {
	return &stepProgressThrottle{last: make(map[stepProgressKey]stepProgressMark)}
}

// admit reports whether p should be persisted, recording it as that rung's new
// mark when it is. It is safe for concurrent callers: packaging reports rung
// completions from its own goroutines.
func (t *stepProgressThrottle) admit(p media.TranscodeProgress) bool {
	k := stepProgressKey{format: p.Format, height: p.Height, width: p.Width}
	t.mu.Lock()
	defer t.mu.Unlock()
	prev, seen := t.last[k]
	switch {
	// Written unconditionally: the first sight of a rung, any state change
	// (queued→running→succeeded/failed), any stage change
	// (encoding→packaging→storing), a terminal 100, and any backwards move (a
	// rung restarting). These are events, not samples of a curve, and dropping
	// one would leave the projection stuck on a stage that has already ended.
	case !seen, p.State != prev.state, p.Stage != prev.stage,
		p.Percent >= 100, p.Percent < prev.percent,
		p.Percent-prev.percent >= progressWriteStep:
	default:
		return false
	}
	t.last[k] = stepProgressMark{state: p.State, stage: p.Stage, percent: p.Percent}
	return true
}

func (s *Service) runTarget(ctx context.Context, row sqlcgen.ClaimDueTranscodeJobsRow) error {
	target := row.TranscodeType
	if target == "" {
		target = TargetAll
	}
	advanced, ok := s.transcoder.(TargetTranscoder)
	if !ok {
		res, err := s.transcoder.Transcode(ctx, row.VideoID, row.SourceKey)
		if err != nil {
			return err
		}
		return s.derivedChange(ctx, row.VideoID, func() error { return s.storeResult(ctx, row.VideoID, res) })
	}
	// THIS RUN'S OUTPUT ADDRESS (0136). Read here rather than carried on the job
	// row so a RETRY recomputes the same answer — nothing has enqueued in
	// between, so the counter has not moved — without a second column to keep in
	// step with the first. A read failure falls back to generation 0, which is
	// the legacy in-place prefix: worse than a fresh directory, identical to
	// what every release before 0136 did, and never a failed job.
	generation, gerr := s.repo.GetVideoTranscodeGeneration(ctx, row.VideoID)
	if gerr != nil {
		slog.WarnContext(ctx, "transcode: generation unreadable; writing the legacy in-place prefix",
			"video_id", row.VideoID.String(), "error", gerr)
		generation = 0
	}
	// One throttle per job: the media layer still calls back once per whole
	// percent, but only a step's worth of movement (or a real transition) turns
	// into a write. See stepProgressThrottle for why a write here stalls ffmpeg.
	throttle := newStepProgressThrottle()
	progress := func(p media.TranscodeProgress) {
		repo, ok := s.repo.(stepRepository)
		if !ok {
			return
		}
		if !throttle.admit(p) {
			return
		}
		_ = repo.UpsertTranscodeStep(ctx, sqlcgen.UpsertTranscodeStepParams{
			TranscodeJobID:  row.ID,
			VideoID:         row.VideoID,
			Format:          p.Format,
			Height:          int32(p.Height),
			Width:           int32(p.Width),
			State:           p.State,
			Stage:           p.Stage,
			ProgressPercent: int16(p.Percent),
		})
	}
	// One probe per job, shared by every target below. A probe is a full source
	// read on a path-less backend, so this is the difference between one and two
	// extra downloads of the original per 'all' job.
	md, err := advanced.Probe(ctx, row.SourceKey)
	if err != nil {
		return err
	}
	// A full job runs ONE encode pass and derives both output classes from it.
	// Splitting it into the two single-target calls below would decode the source
	// an extra time for files the ladder already produced — see
	// media.HLSTranscoder.TranscodeAll.
	//
	// Its failures are attributed to HLS because that is what actually failed:
	// the derivation runs inside HLS packaging, where a fault fails the transcode
	// with nothing promoted, so the playlist state must reflect it.
	if target == TargetAll {
		res, files, err := advanced.TranscodeAll(ctx, row.VideoID, row.SourceKey, int(generation), md, progress)
		if err != nil {
			return &targetRunError{target: TargetHLS, err: err}
		}
		// ONE bracket over both stores: they rewrite the same derived routes,
		// and the bracket closes even when the second store fails, because the
		// first has already promoted a new ladder by then.
		return s.derivedChange(ctx, row.VideoID, func() error {
			if err := s.storeResult(ctx, row.VideoID, res); err != nil {
				return &targetRunError{target: TargetHLS, err: err}
			}
			if err := s.storeWebVideos(ctx, row.VideoID, files); err != nil {
				return &targetRunError{target: TargetWebVideo, err: err}
			}
			return nil
		})
	}
	if target == TargetHLS {
		res, err := advanced.TranscodeHLS(ctx, row.VideoID, row.SourceKey, int(generation), md, progress)
		if err != nil {
			return &targetRunError{target: TargetHLS, err: err}
		}
		if err := s.derivedChange(ctx, row.VideoID, func() error { return s.storeResult(ctx, row.VideoID, res) }); err != nil {
			return &targetRunError{target: TargetHLS, err: err}
		}
	}
	// A standalone web-video rebuild has no ladder to derive from, so it keeps
	// the encode.
	if target == TargetWebVideo {
		files, err := advanced.TranscodeWebVideos(ctx, row.VideoID, row.SourceKey, int(generation), md, progress)
		if err != nil {
			return &targetRunError{target: TargetWebVideo, err: err}
		}
		// No derived-change bracket: on its own this store writes only kind
		// 'rendition' file rows, which no edge-cacheable route reads.
		if err := s.storeWebVideos(ctx, row.VideoID, files); err != nil {
			return &targetRunError{target: TargetWebVideo, err: err}
		}
	}
	return nil
}

// storeResult persists a successful transcode: the video's renditions are
// replaced wholesale and its streaming playlist upserted as ready.
func (s *Service) storeResult(ctx context.Context, videoID uuid.UUID, res media.HLSResult) error {
	if err := s.repo.DeleteVideoRenditions(ctx, videoID); err != nil {
		return err
	}
	for _, r := range res.Renditions {
		if _, err := s.repo.CreateVideoRendition(ctx, sqlcgen.CreateVideoRenditionParams{
			VideoID:   videoID,
			Height:    int32(r.Height),
			Width:     int32(r.Width),
			KeyPrefix: r.KeyPrefix,
			SizeBytes: r.SizeBytes,
		}); err != nil {
			return err
		}
	}
	// Progressive VP9/WebM alternate (when TRANSCODING_VP9_ENABLED): recorded as a
	// single kind='webm' video_file, replacing any prior one, so /download can
	// surface it. Absent when VP9 is off.
	if res.WebMKey != "" || res.WebMOmitted {
		if err := s.repo.DeleteVideoFilesByVideoAndKind(ctx, sqlcgen.DeleteVideoFilesByVideoAndKindParams{
			VideoID: videoID,
			Kind:    "webm",
		}); err != nil {
			return err
		}
	}
	if res.WebMKey != "" {
		if _, err := s.repo.CreateVideoFile(ctx, sqlcgen.CreateVideoFileParams{
			VideoID:      videoID,
			Kind:         "webm",
			StorageKey:   res.WebMKey,
			ContentType:  media.WebMContentType,
			OriginalName: "vp9.webm",
			SizeBytes:    res.WebMBytes,
			Sha256:       res.WebMSHA256,
		}); err != nil {
			return err
		}
	}
	// A duration the probe could not read (a WebM written to a pipe states
	// none) is learned from the tree just written. Fill-only: a probed value is
	// never overwritten and a rerun is a no-op. It runs here, before the
	// promotion and so before the completion hook, because that hook sends the
	// federation Update — which then states the real duration, not PT0S.
	s.fillDuration(ctx, videoID, res.DurationSeconds)
	// The promotion. Format records the packaging shape of the tree MasterKey now
	// points at (migration 0108), so serving can tell a CMAF tree from a legacy
	// MPEG-TS one without probing storage — and so a TRANSCODING_PACKAGER change
	// affects only videos transcoded after it. An empty value is the pre-CMAF
	// shape; the query folds it to 'hls-ts'.
	_, err := s.repo.UpsertStreamingPlaylist(ctx, sqlcgen.UpsertStreamingPlaylistParams{
		VideoID:   videoID,
		MasterKey: res.MasterKey,
		State:     PlaylistReady,
		Format:    res.Format,
	})
	return err
}

// fillDuration records a measured duration when none is stored. Under half a
// second rounds to nothing and stays unknown, like the probe's own rounding.
// Best-effort: the duration is a description of media that is already good, so
// a failed write is logged rather than costing the whole encode a retry.
func (s *Service) fillDuration(ctx context.Context, videoID uuid.UUID, seconds float64) {
	dr, ok := s.repo.(durationRepository)
	rounded := math.Round(seconds)
	if !ok || rounded < 1 || rounded > math.MaxInt32 {
		return
	}
	d := int32(rounded)
	if _, err := dr.FillVideoDurationIfUnknown(ctx, sqlcgen.FillVideoDurationIfUnknownParams{VideoID: videoID, DurationSeconds: &d}); err != nil {
		slog.WarnContext(ctx, "transcode: could not record the measured duration; the video keeps an unknown one",
			"video_id", videoID, "error", err.Error())
	}
}

func (s *Service) storeWebVideos(ctx context.Context, videoID uuid.UUID, files []media.WebVideoResult) error {
	if err := s.repo.DeleteVideoFilesByVideoAndKind(ctx, sqlcgen.DeleteVideoFilesByVideoAndKindParams{
		VideoID: videoID,
		Kind:    "rendition",
	}); err != nil {
		return err
	}
	for _, f := range files {
		if _, err := s.repo.CreateVideoFile(ctx, sqlcgen.CreateVideoFileParams{
			VideoID:      videoID,
			Kind:         "rendition",
			StorageKey:   f.StorageKey,
			ContentType:  media.HLSMP4ContentType,
			OriginalName: fmt.Sprintf("%dp.mp4", f.Height),
			SizeBytes:    f.SizeBytes,
			Sha256:       f.SHA256,
		}); err != nil {
			return err
		}
	}
	return nil
}

// recordFailure reschedules with backoff, or dead-letters after the cap (also
// marking the video's playlist failed so the outcome is observable).
//
// ctx here is the WORKER's context, and it is used only to derive the writes'
// own bookkeeping budget (see bookkeepingCtx): this runs precisely when the job
// was cancelled, so writing through ctx itself would drop the reschedule and
// strand the row in 'running'. The budget is built HERE rather than handed in,
// so it cannot have been spent by the transcode that just failed — a caller that
// built it before runTarget was the >10s stuck-row bug.
func (s *Service) recordFailure(ctx context.Context, row sqlcgen.ClaimDueTranscodeJobsRow, cause error) {
	bookkeeping, cancel := s.bookkeepingCtx(ctx)
	defer cancel()

	attempts := int(row.Attempts) + 1
	msg := cause.Error()
	if len(msg) > maxLastErrorLen {
		msg = msg[:maxLastErrorLen]
	}
	// A PERMANENT failure has already given its final answer: the source and the
	// deployment's configuration decided it, and neither changes between
	// attempts. Retrying spends the job's whole backoff budget — around fifteen
	// minutes with this schedule — restating it. Dead-letter on the first one,
	// down the same path a retry-exhausted job takes, so the recorded outcome,
	// the playlist state and the release hook are all identical; only the waiting
	// is skipped. (media.IsPermanent rather than a local type because permanence
	// is decided where the failure is diagnosed, and internal/media cannot import
	// this package.)
	if attempts >= maxAttempts || media.IsPermanent(cause) {
		// THE LINE THE OPERATOR IS TOLD TO GO AND READ. The dead-letter's own
		// error_detail says "inspect correlated system logs for diagnostic
		// detail", and before this the worker wrote nothing at all for a failed
		// job — three real failures across three queues produced zero WARN or
		// ERROR lines. It carries the run, the originating request and this
		// process, so one grep walks the whole chain.
		s.trace.Failed(bookkeeping, jobtrace.Failure{
			Queue: QueueName, SourceID: row.ID.String(), Resource: row.VideoID.String(),
			Attempt: attempts, State: jobtrace.StateDeadLettered, Err: cause,
		})
		if ferr := s.repo.FailTranscodeJob(bookkeeping, sqlcgen.FailTranscodeJobParams{ID: row.ID, LastError: msg}); ferr != nil {
			slog.ErrorContext(ctx, "transcode: job could not be dead-lettered; the row stays 'running' until the lease sweep",
				"job_id", row.ID, "video_id", row.VideoID, "error", ferr.Error())
		}
		affectsHLS := row.TranscodeType != TargetWebVideo
		var targetErr *targetRunError
		if errors.As(cause, &targetErr) {
			affectsHLS = targetErr.target == TargetHLS
		}
		if affectsHLS {
			// Not an Upsert: a failure knows nothing about what format the last
			// successful transcode wrote, and must not rewrite that record.
			//
			// Bracketed: on a ladder that was serving, this blanks the playlist
			// the per-rendition and audio downloads resolve through — they go
			// from 200 to 404 at the origin with no store having run.
			_ = s.derivedChange(bookkeeping, row.VideoID, func() error {
				return s.repo.MarkStreamingPlaylistFailed(bookkeeping, row.VideoID)
			})
		}
		// Best-effort terminal-failure hook: release a publish-after-transcode
		// hold so the video publishes from its (playable) original rather than
		// staying hidden forever. Fired only on dead-letter, per completed video.
		if s.onFail != nil {
			s.onFail(bookkeeping, row.VideoID)
		}
		return
	}
	s.trace.Failed(bookkeeping, jobtrace.Failure{
		Queue: QueueName, SourceID: row.ID.String(), Resource: row.VideoID.String(),
		Attempt: attempts, State: jobtrace.StateRetryScheduled, Err: cause,
	})
	if rerr := s.repo.RescheduleTranscodeJob(bookkeeping, sqlcgen.RescheduleTranscodeJobParams{
		ID:            row.ID,
		NextAttemptAt: time.Now().UTC().Add(backoff(attempts)),
		LastError:     msg,
	}); rerr != nil {
		slog.ErrorContext(ctx, "transcode: job could not be rescheduled; the row stays 'running' until the lease sweep",
			"job_id", row.ID, "video_id", row.VideoID, "error", rerr.Error())
	}
}

// freeScratch reports the free bytes on the scratch filesystem, and whether the
// answer is usable. A measurement error is reported as UNKNOWN rather than as
// zero: a statfs that fails must not silently halt every transcode on the
// instance.
func (s *Service) freeScratch(ctx context.Context) (uint64, bool) {
	if s.scratchFn == nil {
		return 0, false
	}
	free, err := s.scratchFn()
	if err != nil {
		slog.WarnContext(ctx, "transcode: scratch space could not be measured; admission control is off for this tick",
			"error", err.Error())
		return 0, false
	}
	return free, true
}

// scratchFits reports whether free space covers this source's estimated need.
// An unknown source size admits the job: the floor already passed, and refusing
// work because a size lookup failed would be a worse failure than the one being
// guarded against.
func (s *Service) scratchFits(ctx context.Context, sourceKey string, free uint64) bool {
	repo, ok := s.repo.(sizeRepository)
	if !ok {
		return true
	}
	size, err := repo.GetVideoFileSizeByStorageKey(ctx, sourceKey)
	if err != nil || size <= 0 {
		return true
	}
	need := uint64(size) * scratchMultiple
	if free >= need {
		return true
	}
	slog.WarnContext(ctx, "transcode: deferring job, source too large for the free scratch space",
		"source_bytes", size, "estimated_need_bytes", need, "free_bytes", free)
	return false
}

// backoff is baseBackoff * 2^(attempts-1), capped at maxBackoff.
func backoff(attempts int) time.Duration {
	return retry.Backoff(attempts, baseBackoff, maxBackoff)
}

// Playlist returns a video's streaming playlist row. The bool is false when no
// playlist has been recorded (not transcoded yet, or transcoding disabled) — a
// miss is reported as absent, not an error.
func (s *Service) Playlist(ctx context.Context, videoID uuid.UUID) (sqlcgen.StreamingPlaylist, bool) {
	sp, err := s.repo.GetStreamingPlaylist(ctx, videoID)
	if err != nil {
		return sqlcgen.StreamingPlaylist{}, false
	}
	return sp, true
}

// Renditions returns a video's stored HLS renditions, tallest first (empty when
// none).
func (s *Service) Renditions(ctx context.Context, videoID uuid.UUID) []sqlcgen.VideoRendition {
	rows, err := s.repo.ListVideoRenditions(ctx, videoID)
	if err != nil {
		return nil
	}
	return rows
}
