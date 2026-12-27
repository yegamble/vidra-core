// Package live implements live-stream metadata, stream-key management, and the
// RTMP ingest/replay boundary for vidra-core: a channel owner creates a live
// stream and receives a private stream key (returned once, stored only as a
// SHA-256 hash). The media server flips a stream live/offline through the ingest
// hooks, the api serves live HLS by stream ID, and — when replay is enabled — a
// finished session's recording is republished as a normal on-demand video.
//
// The metadata lifecycle (create / get / list / edit / delete), key
// generation/rotation, and the replay orchestration are all HTTP-agnostic and
// testable without a server or an RTMP stack (the video pipeline and the
// recording store are injected interfaces, faked in tests).
package live

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vidra/vidra-core/internal/audit"
	"github.com/vidra/vidra-core/internal/observability"
	"github.com/vidra/vidra-core/internal/pgconv"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
	"github.com/vidra/vidra-core/internal/video"
)

// Sentinel errors the HTTP layer maps to status codes.
var (
	// ErrNotFound means no live stream matches the lookup.
	ErrNotFound = errors.New("live: not found")
	// ErrInstanceLiveLimit means the publish was refused because the instance
	// already has live_max_instance_lives sessions live (config-parity W11).
	ErrInstanceLiveLimit = errors.New("live: instance simultaneous-live limit reached")
	// ErrUserLiveLimit means the publish was refused because the stream's owner
	// already has live_max_user_lives sessions live (config-parity W11).
	ErrUserLiveLimit = errors.New("live: user simultaneous-live limit reached")
	// ErrOwnerBlocked means the publish was refused because the stream's owner
	// is deactivated (the A16 account block). The RTMP boundary authenticates a
	// KEY, not a session, so a blocked creator keeps a working credential and
	// nothing else in the request path would notice.
	ErrOwnerBlocked = errors.New("live: stream owner is blocked")
)

// streamKeyBytes is the entropy of a raw stream key (256 bits).
const streamKeyBytes = 32

// Repository is the data access the live service needs. *sqlcgen.Queries
// satisfies it directly; tests substitute an in-memory fake.
type Repository interface {
	CreateLiveStream(ctx context.Context, arg sqlcgen.CreateLiveStreamParams) (sqlcgen.CreateLiveStreamRow, error)
	GetLiveStreamByID(ctx context.Context, id uuid.UUID) (sqlcgen.GetLiveStreamByIDRow, error)
	ListLiveStreamsByChannel(ctx context.Context, arg sqlcgen.ListLiveStreamsByChannelParams) ([]sqlcgen.ListLiveStreamsByChannelRow, error)
	CountLiveStreamsByChannel(ctx context.Context, channelID uuid.UUID) (int64, error)
	UpdateLiveStreamKey(ctx context.Context, arg sqlcgen.UpdateLiveStreamKeyParams) error
	UpdateLiveStream(ctx context.Context, arg sqlcgen.UpdateLiveStreamParams) (sqlcgen.UpdateLiveStreamRow, error)
	DeleteLiveStream(ctx context.Context, id uuid.UUID) (int64, error)
	GetLiveStreamByKeyHash(ctx context.Context, streamKeyHash string) (sqlcgen.GetLiveStreamByKeyHashRow, error)
	SetLiveStreamState(ctx context.Context, arg sqlcgen.SetLiveStreamStateParams) error
	ListLivePublicStreams(ctx context.Context, arg sqlcgen.ListLivePublicStreamsParams) ([]sqlcgen.ListLivePublicStreamsRow, error)
	CountLivePublicStreams(ctx context.Context, viewerID pgtype.UUID) (int64, error)
	// Public "Upcoming" listing (migration 0168).
	ListUpcomingLiveStreams(ctx context.Context, arg sqlcgen.ListUpcomingLiveStreamsParams) ([]sqlcgen.ListUpcomingLiveStreamsRow, error)
	CountUpcomingLiveStreams(ctx context.Context, arg sqlcgen.CountUpcomingLiveStreamsParams) (int64, error)
	// Simultaneous-live caps + duration watchdog (config-parity W11).
	CountLiveStreamsLive(ctx context.Context) (int64, error)
	CountLiveStreamsLiveByOwner(ctx context.Context, ownerID uuid.UUID) (int64, error)
	ListOverdueLiveStreams(ctx context.Context, startedBefore pgtype.Timestamptz) ([]sqlcgen.ListOverdueLiveStreamsRow, error)
	// Moderator/owner termination (migration 0141) — see terminate.go.
	TerminateLiveStream(ctx context.Context, arg sqlcgen.TerminateLiveStreamParams) error
}

// VideoPipeline is the on-demand ingest seam the replay conversion drives: create
// a draft on the stream's channel, store the recorded session as its original,
// and finalise through the shared publish pipeline (scan/probe/thumbnail/
// transcode). *video.Service satisfies it; tests inject a fake.
type VideoPipeline interface {
	CreateDraft(ctx context.Context, channelID uuid.UUID, in video.CreateInput) (sqlcgen.Video, error)
	AttachOriginal(ctx context.Context, ownerID, videoID uuid.UUID, in video.UploadInput) (sqlcgen.Video, sqlcgen.VideoFile, error)
	Process(ctx context.Context, videoID uuid.UUID, originalKey string) (sqlcgen.Video, error)
}

// Auditor records the best-effort replay outcome to the durable audit trail
// (ids/result only — never the stream key). *audit.Service satisfies it.
type Auditor interface {
	Record(ctx context.Context, ev audit.Event) error
}

// Live-stream states.
const (
	StateOffline = "offline"
	StateLive    = "live"
	StateEnded   = "ended"
)

// Service holds the live-stream application logic.
type Service struct {
	repo       Repository
	pipeline   VideoPipeline
	recordings RecordingStore
	auditor    Auditor
	control    IngestController
	logger     *slog.Logger

	// Runtime enforcement seams (config-parity W11): provider funcs read the
	// effective instance settings at enforcement time so an admin change
	// applies without a restart. A nil func means "no restriction" (allow
	// replay / unlimited / no duration limit), preserving pre-W11 behaviour
	// for callers that wire none.
	allowReplayFunc      func() bool
	maxInstanceLivesFunc func() int64
	maxUserLivesFunc     func() int64
	maxDurationSecsFunc  func() int64
	// recordingRetention is LIVE_RECORDING_RETENTION. 0 (the default) means
	// "delete a recording as soon as its replay is published"; > 0 means keep
	// every recording that long and let the retention sweep take it. Read
	// through a func so it is a plain config read here and a pinned value in
	// tests. See retention.go.
	recordingRetentionFunc func() time.Duration
	viewers                *ViewerCounter
	now                    func() time.Time
}

// Option customises the Service.
type Option func(*Service)

// WithReplayPipeline wires the on-demand video pipeline used to republish a
// recorded session as a VOD. Without it (and a recording store) replay is a no-op.
func WithReplayPipeline(p VideoPipeline) Option {
	return func(s *Service) { s.pipeline = p }
}

// WithRecordingStore wires access to finished session recordings written by the
// media server. Without it (and a pipeline) replay is a no-op.
func WithRecordingStore(r RecordingStore) Option {
	return func(s *Service) { s.recordings = r }
}

// WithIngestController wires the RTMP ingest's control surface, the only path
// by which a termination can reach the PUBLISHER rather than just the audience.
// Without it (no LIVE_INGEST_CONTROL_URL) termination still ends the broadcast
// and rotates the key, and says plainly that the socket was left alone.
func WithIngestController(c IngestController) Option {
	return func(s *Service) {
		// A typed-nil *HTTPIngestController would make `s.control != nil` true
		// and every drop a wrapped error instead of the honest "not configured"
		// degrade, so the nil case is unwrapped here rather than at four call
		// sites.
		if hc, ok := c.(*HTTPIngestController); ok && hc == nil {
			return
		}
		s.control = c
	}
}

// WithAuditor wires the audit trail for replay outcomes.
func WithAuditor(a Auditor) Option {
	return func(s *Service) { s.auditor = a }
}

// WithLogger overrides the logger used for replay diagnostics.
func WithLogger(l *slog.Logger) Option {
	return func(s *Service) {
		if l != nil {
			s.logger = l
		}
	}
}

// WithAllowReplayFunc wires the runtime live_allow_replay setting (config-
// parity W11): when it reports false, RunReplay produces no VOD regardless of
// the per-stream replay flag. Nil (or not wiring it) means replay is allowed.
func WithAllowReplayFunc(f func() bool) Option {
	return func(s *Service) { s.allowReplayFunc = f }
}

// WithMaxInstanceLivesFunc wires the runtime live_max_instance_lives cap
// enforced at the RTMP publish boundary; 0 = unlimited.
func WithMaxInstanceLivesFunc(f func() int64) Option {
	return func(s *Service) { s.maxInstanceLivesFunc = f }
}

// WithMaxUserLivesFunc wires the runtime live_max_user_lives cap enforced at
// the RTMP publish boundary (counted across all the owner's channels);
// 0 = unlimited.
func WithMaxUserLivesFunc(f func() int64) Option {
	return func(s *Service) { s.maxUserLivesFunc = f }
}

// WithMaxDurationSecsFunc wires the runtime live_max_duration_secs limit the
// SweepOverdueLive watchdog enforces; 0 = no limit.
func WithMaxDurationSecsFunc(f func() int64) Option {
	return func(s *Service) { s.maxDurationSecsFunc = f }
}

// WithRecordingRetention wires the LIVE_RECORDING_RETENTION seam. A nil func
// (the default) reads as 0 — delete on publish.
func WithRecordingRetention(f func() time.Duration) Option {
	return func(s *Service) { s.recordingRetentionFunc = f }
}

// WithViewerCounter wires the concurrent-viewer counter (viewers.go). Without
// it every stream reports no count rather than zero.
func WithViewerCounter(v *ViewerCounter) Option {
	return func(s *Service) { s.viewers = v }
}

// Viewers exposes the wired counter so the HTTP layer can touch it on the
// playlist path and read it on the stream projections. Nil when unwired.
func (s *Service) Viewers() *ViewerCounter { return s.viewers }

// RecordingRetention is the effective retention window right now, read live
// (live_recording_retention_hours) so the worker can report what it is actually
// enforcing rather than a value captured at boot.
func (s *Service) RecordingRetention() time.Duration { return s.recordingRetention() }

// recordingRetention reads the effective retention window.
func (s *Service) recordingRetention() time.Duration {
	if s.recordingRetentionFunc == nil {
		return 0
	}
	d := s.recordingRetentionFunc()
	if d < 0 {
		return 0
	}
	return d
}

// WithNowFunc overrides the clock (the duration watchdog's cutoff math);
// tests inject a fake time.
func WithNowFunc(f func() time.Time) Option {
	return func(s *Service) {
		if f != nil {
			s.now = f
		}
	}
}

// NewService builds the live service.
func NewService(repo Repository, opts ...Option) *Service {
	s := &Service{repo: repo, logger: slog.Default(), now: time.Now}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// allowReplay resolves the effective live_allow_replay setting (default true).
func (s *Service) allowReplay() bool {
	return s.allowReplayFunc == nil || s.allowReplayFunc()
}

// maxInstanceLives / maxUserLives / maxDurationSecs resolve the effective
// limits (0 = unlimited/no limit).
func (s *Service) maxInstanceLives() int64 {
	if s.maxInstanceLivesFunc == nil {
		return 0
	}
	return s.maxInstanceLivesFunc()
}

func (s *Service) maxUserLives() int64 {
	if s.maxUserLivesFunc == nil {
		return 0
	}
	return s.maxUserLivesFunc()
}

func (s *Service) maxDurationSecs() int64 {
	if s.maxDurationSecsFunc == nil {
		return 0
	}
	return s.maxDurationSecsFunc()
}

// Stream is a live stream's metadata. OwnerID/ChannelHandle/ChannelDisplayName
// are populated on Get (from the channel join); zero on Create/List.
type Stream struct {
	ID            uuid.UUID
	ChannelID     uuid.UUID
	Title         string
	Description   string
	Privacy       string
	State         string
	Permanent     bool
	ReplayEnabled bool
	// StartedAt is when the current live session began (stamped on the transition
	// into "live", cleared when it ends). Nil when the stream is not currently
	// live / has never gone live.
	StartedAt *time.Time
	// ScheduledStartAt is the PLANNED start (migration 0168): an announcement,
	// never a trigger. Nil = unscheduled. Cleared by the go-live transition.
	ScheduledStartAt   *time.Time
	CreatedAt          time.Time
	UpdatedAt          time.Time
	OwnerID            uuid.UUID
	ChannelHandle      string
	ChannelDisplayName string
	// OwnerHidden: the owner is banned or closed, so only they and staff see the
	// stream. OwnerBarred: that or suspended, so nothing new is published.
	OwnerHidden, OwnerBarred bool

	// Termination (migration 0141). Set when a moderator — or the owner — ended
	// the broadcast rather than the publisher simply disconnecting; cleared on
	// the next go-live. TerminatedAt nil means "not terminated"; a moderator
	// termination additionally carries a code, and usually the moderator's own
	// words. An OWNER's end has a TerminatedAt and nothing else, which is how
	// the two are told apart without a fifth column.
	TerminatedAt          *time.Time
	TerminatedBy          *uuid.UUID
	TerminationReasonCode string
	TerminationReason     string
}

// Terminated reports whether this stream was ended by a person rather than by a
// publisher disconnect.
func (st Stream) Terminated() bool { return st.TerminatedAt != nil }

// TerminatedByModerator reports whether the termination was a MODERATION action
// (it carries a reason code) rather than the owner ending their own broadcast.
// It is the predicate that decides whether the creator is shown a reason.
func (st Stream) TerminatedByModerator() bool {
	return st.TerminatedAt != nil && st.TerminationReasonCode != ""
}

// LiveCard is one entry of the public "Live now" listing: the minimal, truthful
// projection of a currently-live public stream for a discovery rail. It carries
// only public, currently-available fields — no privacy/state (all entries are
// public+live), no stream key, no viewer count (no server-side counter exists
// yet — see the W4 live-completion dependency). StartedAt is the current
// session's start; nil only for a stream that went live before started_at
// tracking existed.
type LiveCard struct {
	ID                 uuid.UUID
	Title              string
	Description        string
	ChannelHandle      string
	ChannelDisplayName string
	StartedAt          *time.Time
}

// UpcomingCard is one entry of the public "Upcoming" listing: a PUBLIC, offline
// stream with a planned start. Minimal by design — no state/privacy (every entry
// is public+offline) and never the stream key.
type UpcomingCard struct {
	ID                 uuid.UUID
	Title              string
	Description        string
	ChannelHandle      string
	ChannelDisplayName string
	ScheduledStartAt   time.Time
}

// CreateInput is the metadata for a new live stream.
type CreateInput struct {
	// ScheduledStartAt is the optional planned start (already validated by the
	// caller); nil = unscheduled.
	ScheduledStartAt *time.Time
	Title            string
	Description      string
	Privacy          string
	Permanent        bool
	ReplayEnabled    bool
}

// UpdateInput is the editable metadata of an existing live stream.
type UpdateInput struct {
	// ScheduledStartAt REPLACES the planned start; nil clears it.
	ScheduledStartAt *time.Time
	Title            string
	Description      string
	Privacy          string
	Permanent        bool
	ReplayEnabled    bool
}

// Create makes a live stream for a channel and returns it plus the raw stream key
// (shown to the caller exactly once — only its hash is stored). The caller has
// already authorised ownership of channelID.
func (s *Service) Create(ctx context.Context, channelID uuid.UUID, in CreateInput) (Stream, string, error) {
	rawKey, hash, err := generateStreamKey()
	if err != nil {
		return Stream{}, "", err
	}
	privacy := in.Privacy
	if privacy == "" {
		privacy = "public"
	}
	row, err := s.repo.CreateLiveStream(ctx, sqlcgen.CreateLiveStreamParams{
		ChannelID:        channelID,
		Title:            in.Title,
		Description:      in.Description,
		Privacy:          privacy,
		Permanent:        in.Permanent,
		ReplayEnabled:    in.ReplayEnabled,
		StreamKeyHash:    hash,
		ScheduledStartAt: pgconv.TimePtr(in.ScheduledStartAt),
	})
	if err != nil {
		return Stream{}, "", err
	}
	return Stream{
		ID: row.ID, ChannelID: row.ChannelID, Title: row.Title, Description: row.Description,
		Privacy: row.Privacy, State: row.State, Permanent: row.Permanent, ReplayEnabled: row.ReplayEnabled,
		StartedAt: pgconv.TimeOrNil(row.StartedAt), ScheduledStartAt: pgconv.TimeOrNil(row.ScheduledStartAt), CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}, rawKey, nil
}

// Update edits a live stream's mutable metadata (title/description/privacy/
// permanent/replay_enabled). The caller has already authorised ownership. It
// never touches the stream key or the live state. Privacy defaults to "public"
// when empty.
func (s *Service) Update(ctx context.Context, id uuid.UUID, in UpdateInput) (Stream, error) {
	privacy := in.Privacy
	if privacy == "" {
		privacy = "public"
	}
	row, err := s.repo.UpdateLiveStream(ctx, sqlcgen.UpdateLiveStreamParams{
		ID:               id,
		Title:            in.Title,
		Description:      in.Description,
		Privacy:          privacy,
		Permanent:        in.Permanent,
		ReplayEnabled:    in.ReplayEnabled,
		ScheduledStartAt: pgconv.TimePtr(in.ScheduledStartAt),
	})
	if err != nil {
		return Stream{}, ErrNotFound
	}
	return Stream{
		ID: row.ID, ChannelID: row.ChannelID, Title: row.Title, Description: row.Description,
		Privacy: row.Privacy, State: row.State, Permanent: row.Permanent, ReplayEnabled: row.ReplayEnabled,
		StartedAt: pgconv.TimeOrNil(row.StartedAt), ScheduledStartAt: pgconv.TimeOrNil(row.ScheduledStartAt), CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}, nil
}

// Get returns a live stream with its owning channel's id and identity. Miss →
// ErrNotFound. Never returns the stream key.
func (s *Service) Get(ctx context.Context, id uuid.UUID) (Stream, error) {
	r, err := s.repo.GetLiveStreamByID(ctx, id)
	if err != nil {
		return Stream{}, ErrNotFound
	}
	st := Stream{
		ID: r.ID, ChannelID: r.ChannelID, Title: r.Title, Description: r.Description,
		Privacy: r.Privacy, State: r.State, Permanent: r.Permanent, ReplayEnabled: r.ReplayEnabled,
		StartedAt: pgconv.TimeOrNil(r.StartedAt), ScheduledStartAt: pgconv.TimeOrNil(r.ScheduledStartAt), CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
		OwnerID: r.OwnerID, ChannelHandle: r.ChannelHandle, ChannelDisplayName: r.ChannelDisplayName,
		OwnerHidden: r.OwnerHidden, OwnerBarred: r.OwnerBarred,
	}
	applyTermination(&st, r.TerminatedAt, r.TerminatedBy, r.TerminationReasonCode, r.TerminationReason)
	return st, nil
}

// applyTermination copies the migration-0141 columns onto a Stream. One function
// for the two projections that carry them (Get and the channel list) so a
// creator reading their Studio and a creator reading the watch page can never be
// told different things about the same termination.
func applyTermination(st *Stream, at pgtype.Timestamptz, by pgtype.UUID, code *string, reason string) {
	st.TerminatedAt = pgconv.TimeOrNil(at)
	if by.Valid {
		id := uuid.UUID(by.Bytes)
		st.TerminatedBy = &id
	}
	if code != nil {
		st.TerminationReasonCode = *code
	}
	st.TerminationReason = reason
}

// ListByChannel returns one page of a channel's live streams, newest first,
// with the total. This used to return every stream a channel had ever created;
// the caller clamps limit/offset.
func (s *Service) ListByChannel(ctx context.Context, channelID uuid.UUID, limit, offset int32) ([]Stream, int64, error) {
	rows, err := s.repo.ListLiveStreamsByChannel(ctx, sqlcgen.ListLiveStreamsByChannelParams{
		ChannelID:    channelID,
		ResultLimit:  limit,
		ResultOffset: offset,
	})
	if err != nil {
		return nil, 0, err
	}
	total, err := s.repo.CountLiveStreamsByChannel(ctx, channelID)
	if err != nil {
		return nil, 0, err
	}
	out := make([]Stream, 0, len(rows))
	for _, r := range rows {
		st := Stream{
			ID: r.ID, ChannelID: r.ChannelID, Title: r.Title, Description: r.Description,
			Privacy: r.Privacy, State: r.State, Permanent: r.Permanent, ReplayEnabled: r.ReplayEnabled,
			StartedAt: pgconv.TimeOrNil(r.StartedAt), ScheduledStartAt: pgconv.TimeOrNil(r.ScheduledStartAt), CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
		}
		applyTermination(&st, r.TerminatedAt, r.TerminatedBy, r.TerminationReasonCode, r.TerminationReason)
		out = append(out, st)
	}
	return out, total, nil
}

// ListLivePublic returns the public "Live now" listing: currently-live PUBLIC
// streams across all channels, most-recently-started first, paginated, with the
// total matching the same predicate. Unlisted and private streams (and any not
// currently live) never appear. limit/offset are assumed already clamped by the
// caller.
//
// viewerID/viewerAuthed carry WHO is asking, because this rail is per-viewer
// like every other public list: a stream owner the viewer has muted or blocked
// drops out of it (A16 ruling — this was the one public list that took no viewer
// at all, so a muted account's live stream survived on the muter's home page).
// An anonymous caller passes a NULL viewer, which makes both clauses trivially
// true.
func (s *Service) ListLivePublic(ctx context.Context, viewerID uuid.UUID, viewerAuthed bool, limit, offset int) ([]LiveCard, int64, error) {
	viewer := pgtype.UUID{Bytes: viewerID, Valid: viewerAuthed}
	rows, err := s.repo.ListLivePublicStreams(ctx, sqlcgen.ListLivePublicStreamsParams{
		ViewerID:     viewer,
		ResultLimit:  int32(limit),
		ResultOffset: int32(offset),
	})
	if err != nil {
		return nil, 0, err
	}
	total, err := s.repo.CountLivePublicStreams(ctx, viewer)
	if err != nil {
		return nil, 0, err
	}
	out := make([]LiveCard, 0, len(rows))
	for _, r := range rows {
		out = append(out, LiveCard{
			ID: r.ID, Title: r.Title, Description: r.Description,
			ChannelHandle: r.ChannelHandle, ChannelDisplayName: r.ChannelDisplayName,
			StartedAt: pgconv.TimeOrNil(r.StartedAt),
		})
	}
	return out, total, nil
}

// ListUpcoming returns the public "Upcoming" listing (soonest first) with the
// total under the same predicate. channelHandle, when non-empty, narrows it to
// one channel (the channel page). Visibility is the "Live now" rail's: public
// streams only, minus accounts the viewer muted or blocked. limit/offset are
// assumed already clamped.
func (s *Service) ListUpcoming(ctx context.Context, viewerID uuid.UUID, viewerAuthed bool, channelHandle string, limit, offset int) ([]UpcomingCard, int64, error) {
	viewer := pgtype.UUID{Bytes: viewerID, Valid: viewerAuthed}
	var handle *string
	if channelHandle != "" {
		handle = &channelHandle
	}
	rows, err := s.repo.ListUpcomingLiveStreams(ctx, sqlcgen.ListUpcomingLiveStreamsParams{
		ChannelHandle: handle, ViewerID: viewer, ResultLimit: int32(limit), ResultOffset: int32(offset),
	})
	if err != nil {
		return nil, 0, err
	}
	total, err := s.repo.CountUpcomingLiveStreams(ctx, sqlcgen.CountUpcomingLiveStreamsParams{ChannelHandle: handle, ViewerID: viewer})
	if err != nil {
		return nil, 0, err
	}
	out := make([]UpcomingCard, 0, len(rows))
	for _, r := range rows {
		out = append(out, UpcomingCard{
			ID: r.ID, Title: r.Title, Description: r.Description,
			ChannelHandle: r.ChannelHandle, ChannelDisplayName: r.ChannelDisplayName,
			ScheduledStartAt: r.ScheduledStartAt.Time,
		})
	}
	return out, total, nil
}

// RegenerateKey rotates a stream's key and returns the new raw key (once). The
// caller has already authorised ownership.
func (s *Service) RegenerateKey(ctx context.Context, id uuid.UUID) (string, error) {
	rawKey, hash, err := generateStreamKey()
	if err != nil {
		return "", err
	}
	if err := s.repo.UpdateLiveStreamKey(ctx, sqlcgen.UpdateLiveStreamKeyParams{
		ID:            id,
		StreamKeyHash: hash,
	}); err != nil {
		return "", err
	}
	return rawKey, nil
}

// Delete removes a live stream (idempotent: deleting a missing one is a no-op).
// The caller has already authorised ownership.
func (s *Service) Delete(ctx context.Context, id uuid.UUID) error {
	_, err := s.repo.DeleteLiveStream(ctx, id)
	return err
}

// StartIngest authenticates a publisher by the raw stream key it presents (the
// RTMP ingest boundary): it looks the stream up by key hash and flips it to
// "live". An unknown key → ErrNotFound (deny the publish). The HTTP layer gates
// this behind the ingest shared secret.
func (s *Service) StartIngest(ctx context.Context, rawKey string) (uuid.UUID, error) {
	id, _, err := s.StartByIdentity(ctx, rawKey)
	return id, err
}

// StartByIdentity flips a stream live from EITHER its raw key (the first
// on-publish, before the session is renamed) OR its stream ID (an idempotent
// re-invocation after the on-publish redirect renamed the RTMP session to the
// id). It returns the stream id and whether the identity was the raw key
// (needsRename=true) — the HTTP layer issues the rename redirect only then, so a
// post-rename re-invocation is simply allowed without redirecting again (avoiding
// a redirect loop). An unmatched identity → ErrNotFound (deny the publish).
func (s *Service) StartByIdentity(ctx context.Context, ident string) (id uuid.UUID, needsRename bool, err error) {
	// A UUID identity is a post-rename re-invocation of a session that is
	// ALREADY live: re-assert and allow, with no further rename.
	//
	// It is deliberately NOT an authentication. A stream's id is public — the
	// anonymous GET /live/{id} and the public "Live now" rail both hand it out —
	// so treating it as a publish credential made the stream key decorative:
	// anyone could publish to rtmp://host/live/<id> and broadcast to that
	// creator's viewers without ever holding the key. Starting a stream is the
	// key's job; the id only keeps an in-flight session from looping.
	if parsed, perr := uuid.Parse(ident); perr == nil {
		if got, gerr := s.repo.GetLiveStreamByID(ctx, parsed); gerr == nil && got.State == StateLive {
			// A re-assert of an already-live session is neither re-counted
			// against the simultaneous-live caps nor rejectable.
			return parsed, false, nil
		}
		// A well-formed id that is not currently live is refused outright rather
		// than falling through to the key lookup: an id is never a valid key.
		return uuid.Nil, false, ErrNotFound
	}
	row, err := s.repo.GetLiveStreamByKeyHash(ctx, hashStreamKey(ident))
	if err != nil {
		return uuid.Nil, false, ErrNotFound
	}
	// A deactivated owner keeps their stream key, and no HTTP middleware runs on
	// this path, so the block has to be enforced here or not at all.
	if !row.OwnerActive {
		return uuid.Nil, false, ErrOwnerBlocked
	}
	if row.State != StateLive {
		if cerr := s.checkLiveCaps(ctx, row.OwnerID); cerr != nil {
			return uuid.Nil, false, cerr
		}
	}
	if err := s.repo.SetLiveStreamState(ctx, sqlcgen.SetLiveStreamStateParams{ID: row.ID, State: StateLive}); err != nil {
		return uuid.Nil, false, err
	}
	return row.ID, true, nil
}

// checkLiveCaps enforces the simultaneous-live limits (config-parity W11) for
// a session about to transition into "live": live_max_instance_lives across
// the instance, then live_max_user_lives for the stream's owner. 0 = unlimited.
//
// Race posture (deliberate, documented): the check is count-then-set with no
// lock, so two publish callbacks racing through it can overshoot a cap by one.
// RTMP publishes are rare, human-paced events and these caps are operator
// policy knobs, not hard resource guarantees — a pg advisory lock would
// serialise every publish on the instance to close a window that in practice
// never matters. Accepting the small overshoot keeps the hot callback lock-free.
func (s *Service) checkLiveCaps(ctx context.Context, ownerID uuid.UUID) error {
	if limit := s.maxInstanceLives(); limit > 0 {
		n, err := s.repo.CountLiveStreamsLive(ctx)
		if err != nil {
			return err
		}
		if n >= limit {
			return ErrInstanceLiveLimit
		}
	}
	if limit := s.maxUserLives(); limit > 0 {
		n, err := s.repo.CountLiveStreamsLiveByOwner(ctx, ownerID)
		if err != nil {
			return err
		}
		if n >= limit {
			return ErrUserLiveLimit
		}
	}
	return nil
}

// StopIngest ends a publish session for the stream identified by the raw key: a
// permanent stream returns to "offline" (reusable), a one-shot stream becomes
// "ended". An unknown key → ErrNotFound.
func (s *Service) StopIngest(ctx context.Context, rawKey string) (uuid.UUID, error) {
	st, err := s.StopByIdentity(ctx, rawKey)
	if err != nil {
		return uuid.Nil, err
	}
	return st.ID, nil
}

// StopByIdentity ends a publish session identified by EITHER the stream's raw key
// (the harness/OBS path, before the media server renames the RTMP session) OR the
// stream ID (the media-server path, after the on-publish redirect renames the
// session to the id so the raw key never touches the filesystem). It flips the
// state (permanent → offline, one-shot → ended) and returns the full stream so
// the caller can decide whether to trigger a replay. An unmatched identity →
// ErrNotFound.
func (s *Service) StopByIdentity(ctx context.Context, ident string) (Stream, error) {
	var st Stream
	// A UUID identity is the post-rename media-server path.
	if id, perr := uuid.Parse(ident); perr == nil {
		if got, gerr := s.Get(ctx, id); gerr == nil {
			st = got
		}
	}
	// Otherwise resolve the raw key by its hash (the pre-rename / harness path).
	if st.ID == uuid.Nil {
		row, err := s.repo.GetLiveStreamByKeyHash(ctx, hashStreamKey(ident))
		if err != nil {
			return Stream{}, ErrNotFound
		}
		got, gerr := s.Get(ctx, row.ID)
		if gerr != nil {
			return Stream{}, ErrNotFound
		}
		st = got
	}
	next := StateEnded
	if st.Permanent {
		next = StateOffline
	}
	if err := s.repo.SetLiveStreamState(ctx, sqlcgen.SetLiveStreamStateParams{ID: st.ID, State: next}); err != nil {
		return Stream{}, err
	}
	st.State = next
	return st, nil
}

// replayTitleSuffix distinguishes a republished session from the live stream it
// came from (the live view is transient; the VOD persists on the channel).
const replayTitleSuffix = " (replay)"

// RunReplay best-effort republishes a stream's finished recording as a normal
// on-demand video (P12): it opens the recorded session, creates a draft on the
// stream's channel titled from the stream (privacy inherited), stores the
// recording as the draft's original, and finalises through the shared publish
// pipeline (scan/probe/thumbnail/transcode) — so the replay appears as a normal
// published video. It is a no-op when replay is disabled for the stream, when no
// pipeline/recording store is wired, or when no recording exists yet. Every
// failure is logged + audited and swallowed: a replay must NEVER break the
// ingest-stop hook. Intended to be called detached (its own context) after the
// stop hook has already responded.
func (s *Service) RunReplay(ctx context.Context, streamID uuid.UUID) {
	if s.pipeline == nil || s.recordings == nil {
		return // replay not configured on this instance
	}
	if !s.allowReplay() {
		// The instance-level live_allow_replay gate (config-parity W11): when
		// off, no replay is produced regardless of the per-stream flag. The
		// stored flag is untouched — replays resume when the admin re-enables.
		s.logger.InfoContext(ctx, "live replay skipped: live_allow_replay is off", "stream_id", streamID.String())
		return
	}
	st, err := s.Get(ctx, streamID)
	if err != nil {
		return // stream vanished
	}
	if !st.ReplayEnabled {
		return // opt-in only
	}
	if st.OwnerBarred {
		s.logger.InfoContext(ctx, "live replay skipped: the owner is not in good standing", "stream_id", streamID.String())
		return
	}

	rc, filename, err := s.recordings.OpenRecording(streamID)
	if errors.Is(err, ErrNoRecording) {
		// A live session with replay on but no recording on disk (e.g. the media
		// server did not record, or the publish never produced a file). Not an
		// error worth auditing — just note it.
		s.logger.InfoContext(ctx, "live replay: no recording for finished session", "stream_id", streamID.String())
		return
	}
	if err != nil {
		s.replayFailed(ctx, streamID, "open_recording", err)
		return
	}
	defer func() { _ = rc.Close() }()

	title := strings.TrimSpace(st.Title)
	if title == "" {
		title = "Live replay"
	} else {
		title += replayTitleSuffix
	}
	draft, err := s.pipeline.CreateDraft(ctx, st.ChannelID, video.CreateInput{
		Title:       title,
		Description: st.Description,
		Privacy:     st.Privacy,
	})
	if err != nil {
		s.replayFailed(ctx, streamID, "create_draft", err)
		return
	}
	_, file, err := s.pipeline.AttachOriginal(ctx, st.OwnerID, draft.ID, video.UploadInput{
		Filename: filename,
		Reader:   rc,
	})
	if err != nil {
		s.replayFailed(ctx, streamID, "attach_original", err)
		return
	}
	if _, err := s.pipeline.Process(ctx, draft.ID, file.StorageKey); err != nil {
		s.replayFailed(ctx, streamID, "process", err)
		return
	}
	s.logger.InfoContext(ctx, "live replay published", "stream_id", streamID.String(), "video_id", draft.ID.String())
	s.audit(ctx, streamID, observability.ResultSuccess, "video="+draft.ID.String())

	// LIVE_RECORDING_RETENTION = 0: the replay is now the copy, so the
	// intermediate goes. Before this key, recordings were never deleted at all —
	// A26 measured six `.flv` files still on the volume after one lab session,
	// on a volume the operations doc says is not backed up.
	//
	// Deliberately only on the SUCCESS path, and only after Process returned:
	// every failure above returns early, so a replay whose transcode failed
	// keeps its recording, which is the only copy that broadcast will ever have.
	// The failure log says so, in replayFailed.
	//
	// The reader is closed FIRST — the deferred Close above has not run yet, and
	// on a platform that refuses to unlink an open file this would otherwise
	// leave the recording behind with no second attempt.
	if s.recordingRetention() == 0 {
		_ = rc.Close()
		if rerr := s.recordings.RemoveRecording(streamID, filename); rerr != nil {
			s.logger.WarnContext(ctx, "live replay: could not delete the session recording after publishing its replay",
				"stream_id", streamID.String(), "error", rerr)
		}
	}
}

// replayFailed logs and audits a replay-stage failure without leaking the error
// detail into the audit reason (kept to a stable stage label) or the stream key.
func (s *Service) replayFailed(ctx context.Context, streamID uuid.UUID, stage string, cause error) {
	// The retention note is part of the failure, not an aside: an operator
	// reading this line needs to know the bytes are still recoverable and where
	// they are, because a failed replay's recording is the ONLY copy of that
	// broadcast and LIVE_RECORDING_RETENTION decides how long they have.
	s.logger.WarnContext(ctx, "live replay failed; the session recording is KEPT under LIVE_HLS_ROOT/rec (it is the only copy of this broadcast) — re-transcode it before LIVE_RECORDING_RETENTION expires",
		"stream_id", streamID.String(), "stage", stage,
		"recording_retention", s.recordingRetention().String(), "error", cause)
	s.audit(ctx, streamID, observability.ResultFailure, "stage="+stage)
}

// audit records a replay outcome when an auditor is wired (best-effort).
//
// The STREAM goes in resource_id and not into the reason text. A26 measured this
// row landing with an empty resource_id and `stream=<uuid>` inside free text,
// which is unfilterable: the audit list can select every event about one stream
// only if the id is in the column the filter reads.
func (s *Service) audit(ctx context.Context, streamID uuid.UUID, result, reason string) {
	if s.auditor == nil {
		return
	}
	_ = s.auditor.Record(ctx, audit.Event{
		Action:       observability.ActionLiveReplay,
		Result:       result,
		Actor:        audit.ActorSnapshot{Kind: "system"},
		ResourceType: auditResourceLiveStream,
		ResourceID:   streamID.String(),
		Reason:       reason,
	})
}

// SweepOverdueLive is the live_max_duration_secs watchdog (config-parity W11):
// it force-closes every currently-live session whose started_at is older than
// the effective limit. A no-op (0, nil) when the limit is 0/unset. Returns how
// many sessions were closed.
//
// It runs the SAME termination as a moderator's End stream (Terminate, source
// system) and that is the fix for what A26 measured: the watchdog flipped the
// state and 404'd the playlist, and the publisher kept ingesting afterwards —
// "force-closed" named something that had not happened to the only party
// uploading bytes. The state flip removes the AUDIENCE; only the ingest's
// control surface removes the PUBLISHER, and by the time this ran there was one.
//
// What the shared path buys, beyond the drop: the key rotation (without it OBS
// reconnects within seconds and the next sweep cuts it again, so an over-limit
// publisher would bounce every 30 s instead of stopping), the viewer-set reset,
// and an audit row that names the stream in resource_id.
//
// What it deliberately does NOT do is write the row's termination columns — see
// writeTerminatedState. A duration cut is not a person's decision, and the
// creator-facing copy for a stamped terminated_at with no reason code is "You
// ended this stream".
//
// The replay is still left to the ordinary stop path: the recording is open
// while the publisher holds the socket, and the drop is what closes it.
func (s *Service) SweepOverdueLive(ctx context.Context) (int, error) {
	maxSecs := s.maxDurationSecs()
	// No limit is a NULL cutoff, not an early return: the sweep is also what
	// takes a banned or suspended owner off the air, however the ban was made.
	cutoff := pgtype.Timestamptz{}
	if maxSecs > 0 {
		cutoff = pgtype.Timestamptz{Time: s.now().Add(-time.Duration(maxSecs) * time.Second), Valid: true}
	}
	rows, err := s.repo.ListOverdueLiveStreams(ctx, cutoff)
	if err != nil {
		return 0, err
	}
	closed := 0
	for _, r := range rows {
		reason := SystemReasonMaxDuration
		if r.OwnerBarred {
			reason = SystemReasonOwnerBarred
		}
		res, terr := s.Terminate(ctx, r.ID, TerminateInput{Source: SourceSystem, ReasonCode: reason})
		if terr != nil {
			// ErrNotLive is a race, not a failure: the stop hook or a moderator
			// got there between the list and this call, and the session is off
			// the air either way.
			if !errors.Is(terr, ErrNotLive) {
				s.logger.WarnContext(ctx, "live duration watchdog: force-close failed", "stream_id", r.ID.String(), "error", terr)
			}
			continue
		}
		closed++
		s.logger.InfoContext(ctx, "live watchdog force-closed a session",
			"stream_id", r.ID.String(), "reason", reason, "max_duration_secs", maxSecs,
			"publisher_dropped", res.PublisherDropped, "key_rotated", res.KeyRotated)
	}
	return closed, nil
}

// generateStreamKey returns a new high-entropy opaque stream key and its storage
// hash. The raw key goes to the streamer (OBS) exactly once; only the hash is
// persisted. A fast hash (SHA-256) is correct for a high-entropy random token.
func generateStreamKey() (raw, hash string, err error) {
	b := make([]byte, streamKeyBytes)
	if _, err := rand.Read(b); err != nil {
		return "", "", err
	}
	raw = base64.RawURLEncoding.EncodeToString(b)
	return raw, hashStreamKey(raw), nil
}

// hashStreamKey returns the hex SHA-256 of a raw stream key — the stored form and
// the ingest-lookup key.
func hashStreamKey(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}
