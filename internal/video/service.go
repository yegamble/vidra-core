// Package video implements video publishing for vidra-core. This first slice
// covers the metadata lifecycle (create draft, read); files, transcoding, and
// playback land in later slices. It is HTTP-agnostic and testable without a
// server.
package video

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vidra/vidra-core/internal/audit"
	"github.com/vidra/vidra-core/internal/media"
	"github.com/vidra/vidra-core/internal/mediaroute"
	"github.com/vidra/vidra-core/internal/observability"
	"github.com/vidra/vidra-core/internal/pgconv"
	"github.com/vidra/vidra-core/internal/processedupload"
	"github.com/vidra/vidra-core/internal/shortid"
	"github.com/vidra/vidra-core/internal/storage"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// Sentinel errors the HTTP layer maps to status codes.
var (
	// ErrNotFound means no video matches the lookup.
	ErrNotFound = errors.New("video: not found")
	// ErrForbidden means the caller does not own the video.
	ErrForbidden = errors.New("video: not owner")
	// ErrStorageUnavailable means no blob backend is configured (upload routes
	// are only mounted when one is, so this is a guard, not a normal path).
	ErrStorageUnavailable = errors.New("video: storage backend not configured")
	// ErrUnsupportedMedia means the uploaded file's extension is not an accepted
	// video container. This is a cheap first gate; authoritative validation
	// (FFprobe) comes with the transcode pipeline.
	ErrUnsupportedMedia = errors.New("video: unsupported media type")
	// ErrCaptionNotFound means the video has no caption for the requested language.
	ErrCaptionNotFound = errors.New("video: caption not found")
	// ErrInvalidCaption means the caption language or file is invalid (not WebVTT).
	ErrInvalidCaption = errors.New("video: invalid caption")
	// ErrPublished means the operation only applies to a video that has not yet
	// been published (e.g. scheduling a publish time after publication).
	ErrPublished = errors.New("video: already published")
	// ErrMoveRefused means a channel move was refused: the target channel does
	// not exist or has a different owner than the video's current channel.
	ErrMoveRefused = errors.New("video: channel move refused")
	// ErrNotQuarantined means a quarantine approve/reject targeted a video that
	// is not in the 'quarantined' state.
	ErrNotQuarantined = errors.New("video: not quarantined")
	// ErrPasswordRequired means an operation needs the video to hold at least one
	// password but it has none — e.g. setting privacy=password on a video with no
	// passwords. The HTTP layer maps it to 400 (CORE-17 / W1.C2).
	ErrPasswordRequired = errors.New("video: a password-protected video needs at least one password")
	// ErrLastPassword means deleting/replacing would leave a privacy=password
	// video with zero passwords. The HTTP layer maps it to 409.
	ErrLastPassword = errors.New("video: cannot remove the last password of a password-protected video")
	// ErrPasswordNotFound means the referenced password id does not belong to the
	// video. The HTTP layer maps it to 404.
	ErrPasswordNotFound = errors.New("video: password not found")
	// ErrThumbnailUnavailable means server-side frame extraction is not available
	// (no ffmpeg-backed thumbnailer wired). The HTTP layer maps it to 503 (W2.C5).
	ErrThumbnailUnavailable = errors.New("video: thumbnail frame extraction unavailable")
	// ErrStoryboarderUnavailable means no storyboard generator is wired (ffmpeg or
	// ffprobe missing at boot). Nothing serves it over HTTP; it exists so
	// GenerateStoryboard's caller can tell "there is no generator here" apart from
	// "the generator ran and failed".
	ErrStoryboarderUnavailable = errors.New("video: storyboard generation unavailable")
	// ErrNoProcessedOriginal means a frame-pick was requested before the video has
	// a processed original — no stored original, or no probed duration yet. The
	// HTTP layer maps it to 409 (W2.C5).
	ErrNoProcessedOriginal = errors.New("video: no processed original")
	// ErrThumbnailOutOfRange means the requested frame timestamp is outside the
	// half-open interval [0, duration). The HTTP layer maps it to 422 (W2.C5).
	ErrThumbnailOutOfRange = errors.New("video: thumbnail timestamp out of range")
	// ErrReplaceConflict means a source replacement cannot start right now
	// (config-parity W14): the video is not in the published state (still
	// processing, scheduled, quarantined, failed, or a draft with no source),
	// or another replacement is already in flight. The HTTP layer maps it to
	// 409 replace_conflict.
	ErrReplaceConflict = errors.New("video: replacement conflict")
)

// ReplaceRejectedError means a replacement source was refused before anything
// was swapped (malware scan or media probe, config-parity W14) — the video and
// its current source are untouched. The HTTP layer maps it to 422 with the
// client-safe Reason.
type ReplaceRejectedError struct{ Reason string }

func (e *ReplaceRejectedError) Error() string { return "video: replacement rejected: " + e.Reason }

// PasswordValidationError is a 400-class failure validating a video-password
// write (a plaintext outside 6–100 chars, or a replace-all set outside 1–20
// entries). The HTTP layer maps it to 400.
type PasswordValidationError struct{ Message string }

func (e *PasswordValidationError) Error() string { return e.Message }

// EmbedValidationError is a 400-class failure validating an embed-privacy write
// (an unknown status, a whitelist with an empty/invalid domain list, or
// allowed_domains supplied with a non-whitelist status). The HTTP layer maps it
// to 400.
type EmbedValidationError struct{ Message string }

func (e *EmbedValidationError) Error() string { return e.Message }

// The allow-list of original-upload file extensions, split into the always-on
// base containers and the ADDITIONAL set gated by the runtime
// upload_additional_extensions_enabled setting (config-parity W10, mirroring
// PeerTube's transcoding.allow_additional_extensions split). It is
// deliberately a container/extension gate only — the declared content type is
// client-controlled and not trusted; real content validation is FFprobe's job
// in a later slice.
//
// NOTE: the pre-W10 allowlist was the UNION of both sets, so the setting
// defaults ON — a documented deviation from PeerTube's off default (defaulting
// off would have retroactively rejected containers vidra always accepted).
var baseVideoExts = map[string]bool{
	".mp4": true, ".webm": true, ".ogv": true, ".ogg": true,
	// Audio-only containers (podcasts, music). The transcoder packages a
	// source with no video stream as a single audio rendition on the CMAF
	// packager (media.Metadata.AudioOnly), so these are base, not "additional":
	// they are not exotic video containers, and PeerTube accepts them always.
	".mp3": true, ".m4a": true, ".m4b": true, ".aac": true, ".flac": true,
	".wav": true, ".opus": true,
}

// additionalVideoExts is the extended container set (PT's "additional
// extensions"), accepted only while upload_additional_extensions_enabled.
var additionalVideoExts = map[string]bool{
	".m4v": true, ".mov": true, ".mkv": true, ".avi": true, ".mpg": true,
	".mpeg": true, ".ts": true, ".flv": true, ".wmv": true, ".3gp": true,
}

// Repository is the data access the video service needs. *sqlcgen.Queries
// satisfies it directly; tests substitute an in-memory fake.
type Repository interface {
	CreateVideo(ctx context.Context, arg sqlcgen.CreateVideoParams) (sqlcgen.Video, error)
	GetVideoByID(ctx context.Context, id uuid.UUID) (sqlcgen.GetVideoByIDRow, error)
	GetVideoIDByShortCode(ctx context.Context, shortCode string) (uuid.UUID, error)
	GetVideoIDByLegacyUUID(ctx context.Context, id uuid.UUID) (uuid.UUID, error)
	GetChannelByID(ctx context.Context, id uuid.UUID) (sqlcgen.Channel, error)
	ListVideosByChannel(ctx context.Context, arg sqlcgen.ListVideosByChannelParams) ([]sqlcgen.ListVideosByChannelRow, error)
	CountVideosByChannel(ctx context.Context, channelID uuid.UUID) (int64, error)
	ListVideoIDsByChannel(ctx context.Context, channelID uuid.UUID) ([]uuid.UUID, error)
	ListOwnerVideos(ctx context.Context, arg sqlcgen.ListOwnerVideosParams) ([]sqlcgen.ListOwnerVideosRow, error)
	CountOwnerVideos(ctx context.Context, arg sqlcgen.CountOwnerVideosParams) (int64, error)
	ListPublicVideosByChannel(ctx context.Context, arg sqlcgen.ListPublicVideosByChannelParams) ([]sqlcgen.ListPublicVideosByChannelRow, error)
	ListDownloadEnabledVideoIDs(ctx context.Context, ids []uuid.UUID) ([]uuid.UUID, error)
	CountPublicVideosByChannelVisible(ctx context.Context, arg sqlcgen.CountPublicVideosByChannelVisibleParams) (int64, error)
	ListPublicVideosByOwner(ctx context.Context, arg sqlcgen.ListPublicVideosByOwnerParams) ([]sqlcgen.ListPublicVideosByOwnerRow, error)
	CountPublicVideosByOwnerVisible(ctx context.Context, arg sqlcgen.CountPublicVideosByOwnerVisibleParams) (int64, error)
	ListPublicVideosSorted(ctx context.Context, arg sqlcgen.ListPublicVideosSortedParams) ([]sqlcgen.ListPublicVideosSortedRow, error)
	CountPublicVideosSorted(ctx context.Context, arg sqlcgen.CountPublicVideosSortedParams) (int64, error)
	ListPublicVideosRecent(ctx context.Context, arg sqlcgen.ListPublicVideosRecentParams) ([]sqlcgen.ListPublicVideosRecentRow, error)
	ListPublicVideosRanked(ctx context.Context, arg sqlcgen.ListPublicVideosRankedParams) ([]sqlcgen.ListPublicVideosRankedRow, error)
	CountPublicVideosLocal(ctx context.Context, arg sqlcgen.CountPublicVideosLocalParams) (int64, error)
	ListPublicVideosRecentViewer(ctx context.Context, arg sqlcgen.ListPublicVideosRecentViewerParams) ([]sqlcgen.ListPublicVideosRecentViewerRow, error)
	ListPublicVideosRankedViewer(ctx context.Context, arg sqlcgen.ListPublicVideosRankedViewerParams) ([]sqlcgen.ListPublicVideosRankedViewerRow, error)
	CountPublicVideosViewer(ctx context.Context, arg sqlcgen.CountPublicVideosViewerParams) (int64, error)
	// The precomputed trending and popular orders (0212, 0213); see listFeedSnapshot.
	ListTrendingSnapshot(ctx context.Context, arg sqlcgen.ListTrendingSnapshotParams) ([]sqlcgen.ListTrendingSnapshotRow, error)
	ListPopularSnapshot(ctx context.Context, arg sqlcgen.ListPopularSnapshotParams) ([]sqlcgen.ListPopularSnapshotRow, error)
	RefreshTrendingSnapshot(ctx context.Context, snapshotSize int32) (int64, error)
	RefreshPopularSnapshot(ctx context.Context, snapshotSize int32) (int64, error)
	ListSubscriptionVideos(ctx context.Context, arg sqlcgen.ListSubscriptionVideosParams) ([]sqlcgen.ListSubscriptionVideosRow, error)
	CountSubscriptionVideos(ctx context.Context, followerID uuid.UUID) (int64, error)
	ListSavedVideos(ctx context.Context, arg sqlcgen.ListSavedVideosParams) ([]sqlcgen.ListSavedVideosRow, error)
	CountSavedVideos(ctx context.Context, userID uuid.UUID) (int64, error)
	SaveVideo(ctx context.Context, arg sqlcgen.SaveVideoParams) error
	UnsaveVideo(ctx context.Context, arg sqlcgen.UnsaveVideoParams) error
	SearchPublicVideos(ctx context.Context, arg sqlcgen.SearchPublicVideosParams) ([]sqlcgen.SearchPublicVideosRow, error)
	CountSearchPublicVideos(ctx context.Context, arg sqlcgen.CountSearchPublicVideosParams) (int64, error)
	SearchPublicVideosScan(ctx context.Context, arg sqlcgen.SearchPublicVideosScanParams) ([]sqlcgen.SearchPublicVideosScanRow, error)
	CountSearchPublicVideosScan(ctx context.Context, arg sqlcgen.CountSearchPublicVideosScanParams) (int64, error)
	ListPublicVideosByIDs(ctx context.Context, arg sqlcgen.ListPublicVideosByIDsParams) ([]sqlcgen.ListPublicVideosByIDsRow, error)
	ListRelatedVideosFallback(ctx context.Context, arg sqlcgen.ListRelatedVideosFallbackParams) ([]sqlcgen.ListRelatedVideosFallbackRow, error)
	ListAdminVideos(ctx context.Context, arg sqlcgen.ListAdminVideosParams) ([]sqlcgen.ListAdminVideosRow, error)
	CountAdminVideos(ctx context.Context, arg sqlcgen.CountAdminVideosParams) (int64, error)
	UpdateVideo(ctx context.Context, arg sqlcgen.UpdateVideoParams) (sqlcgen.Video, error)
	DeleteVideo(ctx context.Context, id uuid.UUID) error
	CreateVideoFile(ctx context.Context, arg sqlcgen.CreateVideoFileParams) (sqlcgen.VideoFile, error)
	GetVideoFileByKind(ctx context.Context, arg sqlcgen.GetVideoFileByKindParams) (sqlcgen.VideoFile, error)
	ListVideoFiles(ctx context.Context, videoID uuid.UUID) ([]sqlcgen.VideoFile, error)
	ListNewestThumbnailSHA256s(ctx context.Context, videoIDs []uuid.UUID) ([]sqlcgen.ListNewestThumbnailSHA256sRow, error)
	DeleteOtherVideoFilesByKindReturningSHA256(ctx context.Context, arg sqlcgen.DeleteOtherVideoFilesByKindReturningSHA256Params) ([]string, error)
	DeleteVideoFilesByVideoAndKind(ctx context.Context, arg sqlcgen.DeleteVideoFilesByVideoAndKindParams) error
	DeleteVideoFilesByVideoAndKindReturningSHA256(ctx context.Context, arg sqlcgen.DeleteVideoFilesByVideoAndKindReturningSHA256Params) ([]string, error)
	SwapVideoOriginalIfOwner(ctx context.Context, arg sqlcgen.SwapVideoOriginalIfOwnerParams) (sqlcgen.VideoFile, error)
	UpsertCaption(ctx context.Context, arg sqlcgen.UpsertCaptionParams) (sqlcgen.Caption, error)
	ListCaptionsByVideo(ctx context.Context, videoID uuid.UUID) ([]sqlcgen.Caption, error)
	GetCaptionByLang(ctx context.Context, arg sqlcgen.GetCaptionByLangParams) (sqlcgen.Caption, error)
	DeleteCaption(ctx context.Context, arg sqlcgen.DeleteCaptionParams) (int64, error)
	SetVideoState(ctx context.Context, arg sqlcgen.SetVideoStateParams) (sqlcgen.Video, error)
	RecordVideoRejection(ctx context.Context, arg sqlcgen.RecordVideoRejectionParams) error
	UploadRequiresQuarantine(ctx context.Context, id uuid.UUID) (bool, error)
	ListQuarantinedVideos(ctx context.Context, arg sqlcgen.ListQuarantinedVideosParams) ([]sqlcgen.ListQuarantinedVideosRow, error)
	CountQuarantinedVideos(ctx context.Context) (int64, error)
	DeleteVideoTags(ctx context.Context, videoID uuid.UUID) error
	InsertVideoTags(ctx context.Context, arg sqlcgen.InsertVideoTagsParams) error
	ListVideoTags(ctx context.Context, videoID uuid.UUID) ([]string, error)
	ListVideoChapters(ctx context.Context, videoID uuid.UUID) ([]sqlcgen.ListVideoChaptersRow, error)
	VideoHasChapters(ctx context.Context, videoID uuid.UUID) (bool, error)
	DeleteVideoChapters(ctx context.Context, videoID uuid.UUID) error
	InsertVideoChapters(ctx context.Context, arg sqlcgen.InsertVideoChaptersParams) error
	ListVideoPasswords(ctx context.Context, videoID uuid.UUID) ([]sqlcgen.ListVideoPasswordsRow, error)
	ListVideoPasswordHashes(ctx context.Context, videoID uuid.UUID) ([]string, error)
	CountVideoPasswords(ctx context.Context, videoID uuid.UUID) (int64, error)
	InsertVideoPassword(ctx context.Context, arg sqlcgen.InsertVideoPasswordParams) (sqlcgen.InsertVideoPasswordRow, error)
	VideoPasswordExists(ctx context.Context, arg sqlcgen.VideoPasswordExistsParams) (bool, error)
	DeleteVideoPassword(ctx context.Context, arg sqlcgen.DeleteVideoPasswordParams) (int64, error)
	DeleteVideoPasswords(ctx context.Context, videoID uuid.UUID) error
	InsertVideoPasswords(ctx context.Context, arg sqlcgen.InsertVideoPasswordsParams) error
	GetVideoEmbedPrivacy(ctx context.Context, videoID uuid.UUID) (sqlcgen.GetVideoEmbedPrivacyRow, error)
	SetVideoEmbedPrivacy(ctx context.Context, arg sqlcgen.SetVideoEmbedPrivacyParams) error
	ListDueScheduledVideos(ctx context.Context, limit int32) ([]sqlcgen.ListDueScheduledVideosRow, error)
	ListStuckTranscodingVideos(ctx context.Context, arg sqlcgen.ListStuckTranscodingVideosParams) ([]uuid.UUID, error)
	PublishTranscodingVideo(ctx context.Context, id uuid.UUID) (int64, error)
	UpsertVideoMetadata(ctx context.Context, arg sqlcgen.UpsertVideoMetadataParams) (sqlcgen.VideoMetadatum, error)
	GetVideoMetadata(ctx context.Context, videoID uuid.UUID) (sqlcgen.VideoMetadatum, error)
	IncrementVideoViews(ctx context.Context, videoID uuid.UUID) (int64, error)
	GetVideoViews(ctx context.Context, videoID uuid.UUID) (int64, error)
	IncrementVideoViewDay(ctx context.Context, videoID uuid.UUID) error
	ListVideoViewDays(ctx context.Context, arg sqlcgen.ListVideoViewDaysParams) ([]sqlcgen.ListVideoViewDaysRow, error)
	ListChannelViewDays(ctx context.Context, arg sqlcgen.ListChannelViewDaysParams) ([]sqlcgen.ListChannelViewDaysRow, error)
	GetVideoEngagementTotals(ctx context.Context, videoID uuid.UUID) (sqlcgen.GetVideoEngagementTotalsRow, error)
	GetChannelEngagementTotals(ctx context.Context, channelID uuid.UUID) (sqlcgen.GetChannelEngagementTotalsRow, error)
	ListOwnerViewDays(ctx context.Context, arg sqlcgen.ListOwnerViewDaysParams) ([]sqlcgen.ListOwnerViewDaysRow, error)
	GetOwnerChannelStats(ctx context.Context, arg sqlcgen.GetOwnerChannelStatsParams) ([]sqlcgen.GetOwnerChannelStatsRow, error)
	UpsertWatchProgress(ctx context.Context, arg sqlcgen.UpsertWatchProgressParams) (sqlcgen.WatchHistory, error)
	GetWatchProgress(ctx context.Context, arg sqlcgen.GetWatchProgressParams) (sqlcgen.WatchHistory, error)
	ListWatchHistory(ctx context.Context, arg sqlcgen.ListWatchHistoryParams) ([]sqlcgen.ListWatchHistoryRow, error)
	CountWatchHistory(ctx context.Context, userID uuid.UUID) (int64, error)
	ListWatchHistoryInProgress(ctx context.Context, arg sqlcgen.ListWatchHistoryInProgressParams) ([]sqlcgen.ListWatchHistoryInProgressRow, error)
	CountWatchHistoryInProgress(ctx context.Context, userID uuid.UUID) (int64, error)
	DeleteWatchHistoryEntry(ctx context.Context, arg sqlcgen.DeleteWatchHistoryEntryParams) error
	ClearWatchHistory(ctx context.Context, userID uuid.UUID) error
}

// Prober inspects a stored original file and reports whether it is valid,
// playable media. It is the seam for FFprobe/transcoding: when none is
// configured the original is trusted as-is (the upload already passed the
// extension allow-list) and the video is published directly. The real probe is
// wired once FFmpeg is provisioned in the runtime image.
type Prober interface {
	// Probe validates the object at the given storage key and returns its
	// technical metadata, or a non-nil error when it is not usable media.
	Probe(ctx context.Context, storageKey string) (media.Metadata, error)
}

// Scanner checks stored media for malware before it is published. It is the seam
// for a virus scanner (e.g. ClamAV); when none is configured, uploads are not
// scanned. Fail-closed: a not-clean result OR a scan error keeps the video out of
// the published state.
type Scanner interface {
	// Scan reports whether the object at storageKey is clean. A non-nil error
	// means the scan could not complete (treated as unsafe by the caller).
	Scan(ctx context.Context, storageKey string) (clean bool, err error)
}

// Auditor records security-relevant scan outcomes to the durable audit trail
// (safe ids/outcome only — never file content). *audit.Service satisfies it;
// when none is wired the malware-rejection audit event is simply skipped.
type Auditor interface {
	Record(ctx context.Context, ev audit.Event) error
}

// Thumbnailer produces a poster image (JPEG bytes) for the media at storageKey.
// durationSeconds (0 if unknown) hints which frame to grab. It is the seam for
// FFmpeg thumbnail extraction; when none is configured videos publish without a
// poster.
type Thumbnailer interface {
	Thumbnail(ctx context.Context, storageKey string, durationSeconds int) ([]byte, error)
	// ThumbnailAt extracts the exact frame at atSeconds (fractional seconds) from
	// the media at storageKey as JPEG bytes. It backs the frame-pick poster path
	// (UPLOAD-04 / W2.C5); the caller bounds atSeconds against the media duration.
	ThumbnailAt(ctx context.Context, storageKey string, atSeconds float64) ([]byte, error)
}

// Storyboarder produces a seek-preview sprite sheet (JPEG bytes) plus its WebVTT
// sprite map (bytes) for the media at storageKey. durationSeconds (0 if unknown)
// hints the layout. It is the seam for FFmpeg storyboard generation; when none
// is configured videos publish without a storyboard.
type Storyboarder interface {
	Storyboard(ctx context.Context, storageKey string, durationSeconds int) (sprite, vtt []byte, err error)
}

// ScanMode is the malware-scan fallback policy (MALWARE_SCAN_MODE): what to do
// when the scanner cannot complete (a dial/protocol/IO error). An INFECTED
// result always fails the publish, in every mode.
type ScanMode string

const (
	// ScanModeFailClosed (default) keeps unscannable media out of published:
	// a scan error is treated exactly like an infection (state 'failed').
	ScanModeFailClosed ScanMode = "fail-closed"
	// ScanModeFailOpen publishes anyway on a scan error (logged loudly). An
	// infected result still fails. For dev / degraded-scanner operation.
	ScanModeFailOpen ScanMode = "fail-open"
	// ScanModeQuarantine parks unscannable media in the 'quarantined' state for
	// moderator review instead of publishing or failing it outright.
	ScanModeQuarantine ScanMode = "quarantine"
	// ScanModeDisabled is the operator's explicit declaration that this instance
	// ingests unscanned. It is not a fallback policy — the other three decide
	// what happens when a scan cannot complete, this one means there is no scan.
	// It reaches this package only so the mode string round-trips honestly onto
	// admin surfaces; with no scanner wired Process never consults it.
	ScanModeDisabled ScanMode = "disabled"
)

// ValidScanMode reports whether s is one of the four modes.
func ValidScanMode(s string) bool {
	switch ScanMode(s) {
	case ScanModeFailClosed, ScanModeFailOpen, ScanModeQuarantine, ScanModeDisabled:
		return true
	}
	return false
}

// viewDedupeWindow is how long a single viewer's repeated views of a video are
// collapsed into one counted view.
const viewDedupeWindow = time.Hour

// ViewDeduper collapses repeated views from the same viewer within a window. It
// is the abuse-protection seam for view counting (Redis-backed in production);
// when none is configured every recorded view counts.
type ViewDeduper interface {
	// First reports whether key is seen for the first time within window (i.e.
	// the view should be counted).
	First(ctx context.Context, key string, window time.Duration) (bool, error)
}

// Service holds the video application logic.
type Service struct {
	repo                 Repository
	retained             retainedQueries
	blobs                storage.Backend
	prober               Prober
	thumbnailer          Thumbnailer
	storyboarder         Storyboarder
	storyboardGate       func() bool
	additionalExtGate    func() bool
	scanner              Scanner
	artworkScanner       processedupload.Scanner
	protectedArtwork     processedupload.Scanner
	scanMode             ScanMode
	auditor              Auditor
	viewDeduper          ViewDeduper
	quarantineNewUploads func() bool
	onPublish            []func(context.Context, uuid.UUID)
	onQuarantine         []func(context.Context, uuid.UUID)
	onTranscode          func(context.Context, uuid.UUID, string)
	onUpdate             []func(context.Context, uuid.UUID, bool)
	onMove               []func(ctx context.Context, videoID, fromChannelID uuid.UUID, wasFederated bool)
	onDelete             []func(context.Context, uuid.UUID, uuid.UUID, bool)
	onMediaReplaced      []func(context.Context, uuid.UUID, string, string)
	onCaptionChange      []func(ctx context.Context, videoID uuid.UUID, storageKey string, deleted bool)
	// onEdgeDeparture snapshots what a shared cache could be holding for a
	// video that is about to leave public+published (WithEdgeDepartureHook).
	onEdgeDeparture func(ctx context.Context, videoID uuid.UUID) (purge func())
	// anon shares anonymous callers' answers briefly (WithAnonymousCache);
	// nil = every call reads the database.
	anon *anonCache
	// own persists ownership change requests (T21, 0165); nil = the routes
	// answer ErrOwnershipUnavailable.
	own OwnershipRepository
	// uploadUsageRecorder appends a rolling daily-upload-quota ledger event
	// (config-parity W7) after AttachOriginal stores an original. Best-effort;
	// nil = no daily accounting.
	uploadUsageRecorder func(ctx context.Context, ownerID uuid.UUID, bytes int64) error
	// publishDefaults provides the instance publish defaults seeded into
	// CreateDraft when the caller leaves a field unset (config-parity W9).
	// nil = the shipped pre-W9 behaviour.
	publishDefaults func() PublishDefaults
	// transcodeWillRun reports whether a publish would actually enqueue a
	// transcode job that runs — the runtime transcoding_enabled gate AND a wired
	// transcoder (ffmpeg present). The publish-after-transcode hold consults it so
	// a video is never parked behind a gate that can't open (transcoding
	// off/unavailable => publish immediately). nil => treated as "will not run".
	transcodeWillRun func() bool
	// hasLiveTranscodeJob reports whether a live (pending/running) transcode job
	// exists for a video. Wired to transcode.Service.HasLiveJob so the
	// publish-after-transcode update edge case can decide whether to hold a
	// just-published, not-yet-public video. nil => treated as "no live job".
	hasLiveTranscodeJob func(ctx context.Context, videoID uuid.UUID) bool
}

// Option customises the Service.
type Option func(*Service)

// WithProber wires a media prober used by Process to validate originals before
// publishing. Without it, Process publishes the original unprobed.
func WithProber(p Prober) Option {
	return func(s *Service) { s.prober = p }
}

// WithThumbnailer wires a poster-image generator used by Process. Without it,
// videos publish without a thumbnail.
func WithThumbnailer(t Thumbnailer) Option {
	return func(s *Service) { s.thumbnailer = t }
}

// WithScanner wires a malware scanner run by Process before publishing. Without
// it, uploads are not scanned.
func WithScanner(sc Scanner) Option {
	return func(s *Service) { s.scanner = sc }
}

// WithAuditor wires the durable audit trail so Process can record a
// content.upload.malware_rejected event whenever the scanner keeps an upload out
// of the published state (infection, or unscannable under a non-publishing
// policy). Without it, that event is skipped (the state transition still holds).
func WithAuditor(a Auditor) Option {
	return func(s *Service) { s.auditor = a }
}

// WithScanMode sets the malware-scan fallback policy honored by Process on a
// scan error (fail-closed default). Invalid values are ignored (fail-closed
// stays in effect); the config layer validates the string.
func WithScanMode(mode string) Option {
	return func(s *Service) {
		if ValidScanMode(mode) {
			s.scanMode = ScanMode(mode)
		}
	}
}

// WithStoryboarder wires a storyboard generator used by Process. Without it,
// videos publish without a seek-preview storyboard.
func WithStoryboarder(sb Storyboarder) Option {
	return func(s *Service) { s.storyboarder = sb }
}

// WithStoryboardGate wires a dynamic predicate consulted at Process time for
// storyboard generation (storyboards_enabled, config-parity W8): when it
// returns false the publish proceeds without producing a sprite sheet, so an
// admin can turn storyboards off without a restart. Previously stored
// storyboards keep serving either way (the gate covers generation only). A nil
// decider (the default) leaves generation on whenever a Storyboarder is wired.
func WithStoryboardGate(decide func() bool) Option {
	return func(s *Service) { s.storyboardGate = decide }
}

// WithAdditionalExtGate wires the runtime upload_additional_extensions_enabled
// predicate (config-parity W10), consulted per AttachOriginal so an admin can
// restrict uploads to the base container set (.mp4/.webm/.ogv/.ogg) without a
// restart. A nil decider (the default) keeps the full pre-W10 allow-list.
// Already-stored originals are untouched — the gate covers new attachments only.
func WithAdditionalExtGate(decide func() bool) Option {
	return func(s *Service) { s.additionalExtGate = decide }
}

// WithViewDeduper wires per-viewer view de-duplication. Without it, every
// recorded view counts.
func WithViewDeduper(d ViewDeduper) Option {
	return func(s *Service) { s.viewDeduper = d }
}

// WithUploadUsageRecorder wires the rolling daily-upload-quota ledger
// (config-parity W7, default_user_daily_quota_bytes): fn is called after
// AttachOriginal (or ReplaceSource) stores an original, with the owner and the
// stored byte size. Those are the single choke point every original passes
// through — direct upload, chunked upload, URL import, live replay, source
// replacement — so the rolling window sees them all. Best-effort: a recording
// failure never fails the upload (the daily gate is race-tolerant by spec).
//
// It fires once per STORED ORIGINAL, not once per call: the import and
// upload-finalize workers retry the attach → process pipeline, and re-storing
// the same bytes must not bill the owner again. See billStoredOriginal.
func WithUploadUsageRecorder(fn func(ctx context.Context, ownerID uuid.UUID, bytes int64) error) Option {
	return func(s *Service) { s.uploadUsageRecorder = fn }
}

// WithQuarantineNewUploads turns on the upload quarantine gate
// (QUARANTINE_NEW_UPLOADS, product-decisions.md §11): when enabled, Process
// parks a finished upload by a non-privileged owner (role 'user' without
// bypass_quarantine) in the 'quarantined' state instead of publishing. No
// publish hooks fire until a moderator approves it.
func WithQuarantineNewUploads(enabled bool) Option {
	return func(s *Service) { s.quarantineNewUploads = func() bool { return enabled } }
}

// WithQuarantineGate wires a dynamic predicate consulted at Process time for the
// upload quarantine gate, so the effective value can be overridden at runtime
// via the admin instance-settings overlay (fix_plan P10) rather than being fixed
// at boot. Supersedes WithQuarantineNewUploads when both are set (last option
// wins). A nil decider (or neither option) leaves the gate off.
func WithQuarantineGate(decide func() bool) Option {
	return func(s *Service) { s.quarantineNewUploads = decide }
}

// WithPublishHook registers a callback invoked (best-effort, synchronously) after
// a video transitions to the "published" state in Process — the seam federation
// uses to fan a Create out to remote followers, and ATProto uses to enqueue an
// auto cross-post, without this package depending on either. Multiple hooks may
// be registered (each WithPublishHook appends); they run in registration order.
// Without any, Process does no post-publish work.
func WithPublishHook(fn func(context.Context, uuid.UUID)) Option {
	return func(s *Service) { s.onPublish = append(s.onPublish, fn) }
}

// WithQuarantineHook registers a best-effort callback invoked after an upload
// parks in the 'quarantined' review queue (either the new-upload gate or a
// quarantine-mode scan error) — the seam the staff notification uses. Hooks
// append and run in registration order.
func WithQuarantineHook(fn func(context.Context, uuid.UUID)) Option {
	return func(s *Service) { s.onQuarantine = append(s.onQuarantine, fn) }
}

// parkQuarantined moves a processed upload into the quarantine queue and, only
// if that succeeded, tells the quarantine hooks.
func (s *Service) parkQuarantined(ctx context.Context, videoID uuid.UUID) (sqlcgen.Video, error) {
	v, err := s.repo.SetVideoState(ctx, sqlcgen.SetVideoStateParams{ID: videoID, State: "quarantined"})
	if err == nil {
		for _, hook := range s.onQuarantine {
			hook(ctx, videoID)
		}
	}
	return v, err
}

// WithTranscodeHook registers a callback invoked (best-effort, synchronously)
// after a video transitions to "published" in Process, passing the stored
// original's storage key — the seam the HLS transcoding pipeline uses to
// enqueue a durable transcode job without this package depending on the queue.
// It must never block or fail the publish; enqueue errors are the callback's
// concern (log-and-continue).
func WithTranscodeHook(fn func(ctx context.Context, videoID uuid.UUID, sourceKey string)) Option {
	return func(s *Service) { s.onTranscode = fn }
}

// WithUpdateHook registers a callback invoked (best-effort) after a video's
// metadata is updated — federation propagates an Update to remote followers, the
// IPFS mirror re-evaluates derivative pins. Passed the video id and whether the
// video was public+published BEFORE this change, i.e. whether a peer could ever
// have been sent it. Federation needs that second fact to tell a real
// unfederation (public → private, which must retract) from a video that was
// never federated at all (which must stay silent, because a Delete naming it
// would disclose a hidden video's id). Multiple hooks may be registered (each
// call appends); they run in registration order.
func WithUpdateHook(fn func(context.Context, uuid.UUID, bool)) Option {
	return func(s *Service) { s.onUpdate = append(s.onUpdate, fn) }
}

// WithMoveHook registers a callback invoked (best-effort) after a video moved to
// another channel, after the update hooks. It gets the channel the video LEFT and
// whether it was public+published before the move (i.e. whether peers following
// the old channel could hold a copy). Multiple hooks may be registered.
func WithMoveHook(fn func(ctx context.Context, videoID, fromChannelID uuid.UUID, wasFederated bool)) Option {
	return func(s *Service) { s.onMove = append(s.onMove, fn) }
}

// WithDeleteHook registers a callback invoked (best-effort) after a video is
// deleted — federation propagates a Delete, the IPFS mirror unpins the video's
// media. Passed the video id, its channel id, and whether it was public (i.e. had
// been federated). Multiple hooks may be registered (each call appends).
func WithDeleteHook(fn func(context.Context, uuid.UUID, uuid.UUID, bool)) Option {
	return func(s *Service) { s.onDelete = append(s.onDelete, fn) }
}

// WithMediaReplacedHook registers a callback invoked (best-effort) after a
// video's poster, storyboard sprite or original file is replaced while the URL
// it is served at stays the same. Passed the video id and the video_files kind
// ("thumbnail", "storyboard" or "original"), and — for the poster — the
// version token of the bytes that were DISPLACED ("" when there were none or
// they were never hashed). The old token and not the new one, because the old
// poster is what a shared cache holds under its versioned URL, and the write
// erases the only record of it.
//
// It exists for exactly one consumer: CDN invalidation. These assets are
// served from a URL that does not change when their bytes do
// (/api/v1/videos/<id>/thumbnail, /storyboard.jpg, /original), so a shared
// cache holding the old bytes keeps serving them — which the A32/A33 edge run
// measured, with the origin at one digest and the edge still at the previous
// one. The original is the case that is easy to miss: a source replacement
// stores it at a NEW versioned key, which reads like a new URL and is not one,
// because the edge caches by route.
//
// IT IS ON THE SERVICE, NOT ON THE HANDLER, because the write sites are not all
// handlers: the storyboard is regenerated by the publish path, by a source
// replacement and by the backfill worker (internal/storyboardbackfill), and
// that last one runs in a process where no HTTP server exists. A hook per
// handler would have covered the creator's upload and quietly missed the other
// three.
//
// It fires only for a video an edge could actually be holding — public and
// published, delivery.Request.Eligible's own fence — so a private video's
// poster replacement spends nothing.
func WithMediaReplacedHook(fn func(context.Context, uuid.UUID, string, string)) Option {
	return func(s *Service) { s.onMediaReplaced = append(s.onMediaReplaced, fn) }
}

// WithEdgeDepartureHook registers the two-phase invalidation for a video this
// SERVICE takes out of public+published while rewriting, in place, bytes a
// shared cache may hold. fn is called BEFORE the change, while the rows still
// name what was reachable, and returns the purge to run AFTER it.
//
// The one such transition today is a file sent to an already-published video
// (AttachOriginal): it has no state gate, moves the video to `processing`, and
// the publish pipeline then overwrites the original at its deterministic key
// and regenerates the poster and the storyboard. WithMediaReplacedHook cannot
// cover it — by the time those assets are rewritten the video is `processing`,
// which is outside that hook's fence — and the transitions the HTTP layer
// drives (privacy flip, block, delete) never pass through here.
//
// It is on the service for the reason the media-replaced hook is: the callers
// are a request handler AND the upload-finalize worker, and a purge hung on the
// handler would miss every upload large enough to be sent in chunks.
func WithEdgeDepartureHook(fn func(ctx context.Context, videoID uuid.UUID) (purge func())) Option {
	return func(s *Service) { s.onEdgeDeparture = fn }
}

// edgeDeparture takes the pre-change snapshot for v and returns the purge that
// follows the change; a no-op for a video no edge could be holding, so a first
// upload to a draft spends nothing.
func (s *Service) edgeDeparture(ctx context.Context, v sqlcgen.GetVideoByIDRow) func() {
	if s.onEdgeDeparture == nil || !edgeServableVideo(v.Privacy, v.State) {
		return func() {}
	}
	if purge := s.onEdgeDeparture(ctx, v.ID); purge != nil {
		return purge
	}
	return func() {}
}

// WithCaptionChangeHook registers a callback invoked (best-effort, synchronously)
// after a caption track is stored or replaced (deleted=false) and after one is
// removed (deleted=true), with the track's storage key. The IPFS mirror is the
// consumer: a caption is pinned under its stable key, so a deleted track stayed
// pinned and retrievable and a replaced one stayed pinned under its old bytes
// (Tier A F5). Unlike WithMediaReplacedHook it carries no edge fence — whether
// the video is mirror-eligible is the consumer's decision.
func WithCaptionChangeHook(fn func(ctx context.Context, videoID uuid.UUID, storageKey string, deleted bool)) Option {
	return func(s *Service) { s.onCaptionChange = append(s.onCaptionChange, fn) }
}

// fireCaptionChange runs the caption hooks.
func (s *Service) fireCaptionChange(ctx context.Context, videoID uuid.UUID, key string, deleted bool) {
	for _, hook := range s.onCaptionChange {
		hook(ctx, videoID, key, deleted)
	}
}

// fireMediaReplaced runs the replacement hooks for a video that an edge could be
// holding. Best-effort and synchronous, like every other hook here: the hooks
// themselves detach whatever needs detaching.
func (s *Service) fireMediaReplaced(ctx context.Context, videoID uuid.UUID, kind, replacedVersion, privacy, state string) {
	if len(s.onMediaReplaced) == 0 || !edgeServableVideo(privacy, state) {
		return
	}
	for _, hook := range s.onMediaReplaced {
		hook(ctx, videoID, kind, replacedVersion)
	}
}

// ThumbnailVersion is the version token of the poster a video holds right now
// (mediaroute.ThumbnailVersion of its recorded hash), or "" when it has no
// poster or the poster has no usable hash.
//
// It is the cache key a versioned poster URL carries, so the two things that
// need it are the ones that must agree: whatever names that URL, and whatever
// invalidates it. (A replacement does NOT read it here: it takes the displaced
// version from its own delete — see replacePoster.)
func (s *Service) ThumbnailVersion(ctx context.Context, videoID uuid.UUID) string {
	f, err := s.repo.GetVideoFileByKind(ctx, sqlcgen.GetVideoFileByKindParams{VideoID: videoID, Kind: "thumbnail"})
	if err != nil {
		// "No poster" and "could not find out" both answer "", and only the
		// second is a fault: a caller that names the bare URL on "" is correct
		// for a miss and merely degraded for a failed read, so it is logged
		// rather than passed off as a video without a poster.
		if !errors.Is(err, pgx.ErrNoRows) {
			slog.WarnContext(ctx, "could not read the poster's version; treating it as unversioned",
				"video_id", videoID.String(), "error", err)
		}
		return ""
	}
	return mediaroute.ThumbnailVersion(f.Sha256)
}

// NewestThumbnailVersions is ThumbnailVersion for a whole page of videos in ONE
// query: video id -> the version token of its newest poster row. A video with no
// poster, or whose newest poster has no usable hash, is absent. The error is
// returned so the caller can tell "none" from "could not find out".
func (s *Service) NewestThumbnailVersions(ctx context.Context, videoIDs []uuid.UUID) (map[uuid.UUID]string, error) {
	rows, err := s.repo.ListNewestThumbnailSHA256s(ctx, videoIDs)
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]string, len(rows))
	for _, r := range rows {
		if v := mediaroute.ThumbnailVersion(r.Sha256); v != "" {
			out[r.VideoID] = v
		}
	}
	return out, nil
}

// ThumbnailVersions is ThumbnailVersion for EVERY poster row the video holds:
// concurrent replacements can leave duplicates, and an edge may hold any one of
// their versioned URLs. A failed read is returned, so the caller can say its
// URL set is short rather than pass it off as complete; the bare URL needs no row — the same degraded answer ThumbnailVersion gives.
func (s *Service) ThumbnailVersions(ctx context.Context, videoID uuid.UUID) ([]string, error) {
	files, err := s.repo.ListVideoFiles(ctx, videoID)
	if err != nil {
		return nil, err
	}
	var sums []string
	for _, f := range files {
		if f.Kind == "thumbnail" {
			sums = append(sums, f.Sha256)
		}
	}
	return mediaroute.ThumbnailVersions(sums), nil
}

// edgeServableVideo is delivery.Request.Eligible's fence, re-derived here rather
// than imported: public AND published is the only state in which a media object
// has ever been handed to a shared cache.
func edgeServableVideo(privacy, state string) bool {
	return privacy == "public" && state == "published"
}

// NewService builds the video service. blobs is the media storage backend used
// by uploads; it may be nil when uploads are not wired (e.g. some tests).
func NewService(repo Repository, blobs storage.Backend, opts ...Option) *Service {
	// Recovery uses guarded SQL that a cache decorator need not expose.
	retained, _ := repo.(retainedQueries)
	s := &Service{repo: repo, retained: retained, blobs: blobs, scanMode: ScanModeFailClosed}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// CreateInput is validated, normalized video-creation data. Privacy must already
// be one of public/unlisted/private (the HTTP layer validates and defaults it).
type CreateInput struct {
	Title       string
	Description string
	Privacy     string
	// Category, Language, License are optional taxonomy ids (empty = unset). The
	// HTTP layer validates non-empty values against the GET /videos/config maps.
	Category string
	Language string
	License  string
	// Support is PeerTube's free-text "support" field (markdown, <= MaxSupportLen
	// characters; the HTTP layer enforces it). nil = not provided, so the new
	// video INHERITS its channel's support text at create time (PeerTube's
	// behaviour); a non-nil value, even "", is the creator's explicit choice
	// and wins ("" = deliberately none).
	Support *string
	// Tags is the video's free-form tag set (the HTTP layer validates count and
	// length limits; normalization happens here via NormalizeTags).
	Tags []string
	// PublishAt optionally schedules the publish transition: once the upload is
	// processed the video parks in the 'scheduled' state until this time (the
	// HTTP layer validates it lies in the future). Nil = publish immediately on
	// processing.
	PublishAt *time.Time
	// IsSensitive marks the video as sensitive content (instance-platform-info):
	// excluded from public browse/search when the instance policy is "hide";
	// otherwise presentation-only.
	IsSensitive bool
	// SensitiveFlags are the kinds of sensitive content (SensitiveFlags const
	// set); any flag implies IsSensitive. Normalised here.
	SensitiveFlags []string
	// SensitiveReason is the creator's optional content-warning text shown next to
	// a sensitive video (empty = none). Stored regardless of IsSensitive; the
	// frontend pairs the two. Trimmed here; the HTTP layer caps its length.
	SensitiveReason string
	// CommentsPolicy is the per-video comment policy (config-parity W9), one of
	// CommentsPolicyEnabled/CommentsPolicyDisabled; "" seeds the instance's
	// default_comment_policy (via the WithPublishDefaultsFunc seam). The HTTP
	// layer validates non-empty values.
	CommentsPolicy string
	// DownloadEnabled is the per-video download policy (config-parity W9). It
	// LAYERS on the instance-wide downloads_enabled setting: instance off => no
	// downloads regardless; instance on => this flag decides. nil seeds the
	// instance's default_download_enabled.
	DownloadEnabled *bool
	// PublishAfterTranscode opts the video into the publish-after-transcode hold:
	// once processed it parks in 'transcoding' (hidden from every public surface)
	// until its HLS transcode completes, rather than publishing while transcoding
	// (the default false — current behavior). Ignored when transcoding is
	// disabled/unavailable (the video publishes immediately) and when a future
	// publish_at is set (time-gating takes precedence, v1 scope).
	PublishAfterTranscode bool
}

// Per-video comment-policy values (config-parity W9); requires_approval (0161)
// holds comments from anyone but the video's reviewers until one approves it.
const (
	CommentsPolicyEnabled          = "enabled"
	CommentsPolicyDisabled         = "disabled"
	CommentsPolicyRequiresApproval = "requires_approval"
)

// IsCommentsPolicy reports whether v is a valid per-video comment policy.
func IsCommentsPolicy(v string) bool {
	return v == CommentsPolicyEnabled || v == CommentsPolicyDisabled || v == CommentsPolicyRequiresApproval
}

// PublishDefaults are the instance-level publish defaults (config-parity W9,
// defaults.publish) seeded into a new video wherever the caller leaves the
// matching CreateInput field unset — the HTTP create handler, channel-sync
// drafts, and live-replay drafts all seed through the same seam.
type PublishDefaults struct {
	Privacy         string // one of public|unlisted|private
	License         string // taxonomy licence id; "" = no default licence
	CommentsPolicy  string // CommentsPolicyEnabled | CommentsPolicyDisabled
	DownloadEnabled bool
}

// shippedPublishDefaults preserve pre-W9 behaviour when no provider is wired:
// omitted privacy meant private, no licence, comments and downloads allowed.
func shippedPublishDefaults() PublishDefaults {
	return PublishDefaults{Privacy: "private", CommentsPolicy: CommentsPolicyEnabled, DownloadEnabled: true}
}

// WithPublishDefaultsFunc wires the runtime provider for the instance publish
// defaults (default_video_privacy / default_video_licence /
// default_comment_policy / default_download_enabled), consulted per CreateDraft
// so admin changes apply without a restart.
func WithPublishDefaultsFunc(fn func() PublishDefaults) Option {
	return func(s *Service) { s.publishDefaults = fn }
}

// WithTranscodeReadinessFunc wires the "will a transcode actually run" predicate
// consulted by the publish-after-transcode hold (transcoder wired AND runtime
// transcoding_enabled). When it returns false the flag is ignored and Process
// publishes immediately — a video is never stranded behind a hold that can never
// be released. nil (the default) disables the hold entirely.
func WithTranscodeReadinessFunc(fn func() bool) Option {
	return func(s *Service) { s.transcodeWillRun = fn }
}

// WithLiveTranscodeChecker wires the live-transcode-job predicate consulted by
// the publish-after-transcode update edge case (a PATCH toggling the flag on an
// already-published, not-yet-public video with a job still running holds it in
// 'transcoding' until that job finishes). nil (the default) leaves the flag a
// pure metadata write with no state change.
func WithLiveTranscodeChecker(fn func(ctx context.Context, videoID uuid.UUID) bool) Option {
	return func(s *Service) { s.hasLiveTranscodeJob = fn }
}

// CreateDraft creates a new draft video under the given channel. Ownership is
// enforced by the caller (the HTTP layer checks channel ownership first).
func (s *Service) CreateDraft(ctx context.Context, channelID uuid.UUID, in CreateInput) (sqlcgen.Video, error) {
	// A brand-new video has no passwords, so it can never be created directly as
	// privacy=password (CORE-17: a password video needs >=1 password). The studio
	// flow creates the draft, adds a password, then flips privacy.
	if in.Privacy == PrivacyPassword {
		return sqlcgen.Video{}, ErrPasswordRequired
	}
	// Seed unset fields from the instance publish defaults (config-parity W9).
	// The seam covers every draft producer — the HTTP handler, channel-sync,
	// and live replays — so admin defaults apply uniformly. The seeded privacy
	// can never be "password" (the enum excludes it: a password video needs a
	// password first).
	def := shippedPublishDefaults()
	if s.publishDefaults != nil {
		def = s.publishDefaults()
	}
	privacy := in.Privacy
	if privacy == "" {
		privacy = def.Privacy
	}
	license := in.License
	if license == "" {
		license = def.License
	}
	commentsPolicy := in.CommentsPolicy
	if commentsPolicy == "" {
		commentsPolicy = def.CommentsPolicy
	}
	if commentsPolicy == "" {
		commentsPolicy = CommentsPolicyEnabled // defensive: a provider returning zero values
	}
	downloadEnabled := def.DownloadEnabled
	if in.DownloadEnabled != nil {
		downloadEnabled = *in.DownloadEnabled
	}
	support := in.Support
	if support == nil {
		// Inherit the channel's text as a snapshot. Best-effort: a failed
		// lookup must not block creating the video (the creator can still set
		// it by hand), so it is logged, never returned.
		ch, cerr := s.repo.GetChannelByID(ctx, channelID)
		switch {
		case cerr == nil:
			support = ch.Support
		case !errors.Is(cerr, pgx.ErrNoRows):
			slog.WarnContext(ctx, "could not read the channel's support text to inherit; creating without it",
				"channel_id", channelID, "error", cerr)
		}
	}
	v, err := s.repo.CreateVideo(ctx, sqlcgen.CreateVideoParams{
		ChannelID:       channelID,
		Title:           strings.TrimSpace(in.Title),
		Description:     strings.TrimSpace(in.Description),
		Privacy:         privacy,
		Category:        nilIfEmpty(in.Category),
		Language:        nilIfEmpty(in.Language),
		License:         nilIfEmpty(license),
		PublishAt:       timestamptz(in.PublishAt),
		IsSensitive:     in.IsSensitive || len(in.SensitiveFlags) > 0,
		SensitiveFlags:  NormalizeSensitiveFlags(in.SensitiveFlags),
		SensitiveReason: strings.TrimSpace(in.SensitiveReason),
		Support:         nilIfEmpty(pgconv.Deref(support)),
		CommentsPolicy:  commentsPolicy,
		DownloadEnabled: downloadEnabled,

		PublishAfterTranscode: in.PublishAfterTranscode,
	})
	if err != nil {
		return sqlcgen.Video{}, err
	}
	if tags := NormalizeTags(in.Tags); len(tags) > 0 {
		if err := s.repo.InsertVideoTags(ctx, sqlcgen.InsertVideoTagsParams{VideoID: v.ID, Tags: tags}); err != nil {
			return sqlcgen.Video{}, err
		}
	}
	return v, nil
}

// MaxTagsPerVideo and MaxTagLen are the free-form tag limits (product-decisions
// §18): at most 5 tags of at most 50 characters each (after normalization).
const (
	// MaxSupportLen is PeerTube's SUPPORT max (1000 characters) for both the
	// channel and the video support text; migration 0159 CHECKs the same.
	MaxSupportLen = 1000

	MaxTagsPerVideo = 5
	MaxTagLen       = 50
)

// NormalizeTags lowercases and trims tags, dropping empties and duplicates
// while preserving first-seen order. It is the single normalization used on
// both write paths, so stored tags are always exact-matchable lowercased.
func NormalizeTags(tags []string) []string {
	seen := make(map[string]bool, len(tags))
	out := make([]string, 0, len(tags))
	for _, t := range tags {
		t = strings.ToLower(strings.TrimSpace(t))
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	return out
}

// Tags returns a video's tag set (alphabetical; empty when none).
func (s *Service) Tags(ctx context.Context, videoID uuid.UUID) ([]string, error) {
	return s.repo.ListVideoTags(ctx, videoID)
}

// UploadInput is a video's original file as read from the request: the declared
// filename and content type (both untrusted, stored for display only) and the
// byte stream itself.
type UploadInput struct {
	Filename    string
	ContentType string
	Reader      io.Reader
	// InputSize records transferred bytes for the daily quota when a larger
	// private input is reconstructed into a smaller stored download.
	InputSize     int64
	Reconstructed bool
}

// AttachOriginal stores the original file for a video and moves it from draft to
// processing. Only the owner may upload (non-owner → ErrForbidden, unknown id →
// ErrNotFound). It is a full replace: any previously stored original record for
// the video is removed first and the blob is overwritten at a deterministic key,
// so a re-upload leaves exactly one original. Transcoding into renditions is a
// later slice; this only lands the source bytes and flips state.
func (s *Service) AttachOriginal(ctx context.Context, ownerID, videoID uuid.UUID, in UploadInput) (sqlcgen.Video, sqlcgen.VideoFile, error) {
	if s.blobs == nil {
		return sqlcgen.Video{}, sqlcgen.VideoFile{}, ErrStorageUnavailable
	}
	v, err := s.GetByID(ctx, videoID)
	if err != nil {
		return sqlcgen.Video{}, sqlcgen.VideoFile{}, err
	}
	if v.OwnerID != ownerID {
		return sqlcgen.Video{}, sqlcgen.VideoFile{}, ErrForbidden
	}
	ext, ok := s.acceptedExt(in.Filename)
	if !ok {
		// Fall back to the declared content type — e.g. a URL import from a path
		// with no file extension (`/download?id=…`) served as `Content-Type:
		// video/mp4`. The multipart upload path always has a real filename, so
		// this only matters for import. The mapped extension passes back through
		// the same gate so a content-type synonym can't bypass the runtime
		// additional-extensions setting.
		if ctExt, ctOK := extForContentType(in.ContentType); ctOK {
			ext, ok = AcceptedVideoExtGated("x"+ctExt, s.additionalExtsAllowed())
		}
	}
	if !ok {
		return sqlcgen.Video{}, sqlcgen.VideoFile{}, ErrUnsupportedMedia
	}

	key := originalKey(videoID, ext)
	if in.Reconstructed {
		key = processedupload.SourceKey(videoID)
	}
	// The digest of whatever original is currently recorded, read BEFORE the row
	// is dropped: it is what tells a retry apart from a new upload when the
	// daily-quota ledger is appended below.
	//
	// The two failure modes are NOT interchangeable. No row means there is
	// genuinely no prior original, so the upload below is new and bills. Any
	// other error means we could not find out — and treating "don't know" as
	// "no prior" is exactly the double-bill this guard exists to prevent, since
	// a transient database blip on a retry attempt would silently bill the owner
	// a second time. So it fails the attempt instead: the caller retries, the
	// read happens again, and nothing has been charged in the meantime.
	priorSum := ""
	switch cur, cerr := s.repo.GetVideoFileByKind(ctx, sqlcgen.GetVideoFileByKindParams{
		VideoID: videoID,
		Kind:    "original",
	}); {
	case cerr == nil:
		priorSum = cur.Sha256
	case !errors.Is(cerr, pgx.ErrNoRows):
		return sqlcgen.Video{}, sqlcgen.VideoFile{}, cerr
	}
	// A file sent to a video that is ALREADY public and published: nothing here
	// refuses it, and from this point it rewrites bytes a shared cache holds.
	// Snapshot now, while the rows still name them (the delete below erases the
	// original's); purge on EVERY way out past that delete, because a failure
	// further down has still removed the row or overwritten the object.
	purgeEdge := s.edgeDeparture(ctx, v)
	if err := s.repo.DeleteVideoFilesByVideoAndKind(ctx, sqlcgen.DeleteVideoFilesByVideoAndKindParams{
		VideoID: videoID,
		Kind:    "original",
	}); err != nil {
		return sqlcgen.Video{}, sqlcgen.VideoFile{}, err
	}
	defer purgeEdge()
	size, sum, err := storage.PutSizedHashed(ctx, s.blobs, key, in.Reader, storage.SizeUnknown)
	if err != nil {
		return sqlcgen.Video{}, sqlcgen.VideoFile{}, err
	}
	file, err := s.repo.CreateVideoFile(ctx, sqlcgen.CreateVideoFileParams{
		VideoID:      videoID,
		Kind:         "original",
		StorageKey:   key,
		ContentType:  strings.TrimSpace(in.ContentType),
		OriginalName: strings.TrimSpace(in.Filename),
		SizeBytes:    size,
		Sha256:       sum,
	})
	if err != nil {
		return sqlcgen.Video{}, sqlcgen.VideoFile{}, err
	}
	updated, err := s.repo.SetVideoState(ctx, sqlcgen.SetVideoStateParams{ID: videoID, State: "processing"})
	if err != nil {
		return sqlcgen.Video{}, sqlcgen.VideoFile{}, err
	}
	// Daily-quota ledger (config-parity W7): record the stored bytes against
	// the owner's rolling 24h window. Best-effort by design, and billed once per
	// stored original — see billStoredOriginal.
	s.billStoredOriginal(ctx, ownerID, priorSum, sum, max(size, in.InputSize))
	return updated, file, nil
}

// billStoredOriginal appends the daily-quota ledger event for a stored original,
// unless the bytes just written are the ones already recorded there.
//
// The ledger follows the STORED ORIGINAL, not the call that stored it, and that
// distinction became load-bearing when upload completion moved onto a queue. Two
// callers now RETRY the attach → process pipeline — the URL-import worker and
// the upload-finalize worker, five attempts each — so a failure in a LATER stage
// re-runs AttachOriginal over the same bytes. Billing per call charged the owner
// again on every attempt, up to five times for one upload, and silently ate
// their daily allowance. The synchronous paths never retried, which is why the
// per-call form survived this long.
//
// priorSum is the digest of the original this write replaced (empty when there
// was none, or when it predates digest recording). An identical digest means the
// same content is at the same key: the same original, already billed.
//
// The trade-off, stated plainly: re-uploading byte-identical content to a video
// on purpose does not bill a second time. That is the correct answer for what
// the ledger measures — one object, one key, the same bytes, no growth in what
// the account stores — and it is the same condition a retry produces, which is
// why one rule covers both. Genuinely different content bills, always.
func (s *Service) billStoredOriginal(ctx context.Context, ownerID uuid.UUID, priorSum, sum string, size int64) {
	if s.uploadUsageRecorder == nil {
		return
	}
	if priorSum != "" && sum != "" && priorSum == sum {
		return
	}
	_ = s.uploadUsageRecorder(ctx, ownerID, size)
}

// ReplaceSource stores a NEW source version for an already-published video —
// the video file replacement flow (config-parity W14, PT video_file.update).
//
// SEMANTICS (the in-place-swap source-version model; see also
// media.OriginalVideoKey): the video's identity — id, URLs, metadata, title,
// policies — never changes. The new source lands at a fresh VERSIONED key
// (web-videos/<id>.rN<ext>), is scanned and probed BEFORE anything is swapped
// (a rejected replacement leaves the video fully intact), and only then does
// the kind='original' file row flip to the new key. Playback keeps working
// throughout: the HLS tree players are streaming belongs to the previous
// generation and is only superseded when the re-transcode (enqueued by the
// caller with the returned file's key) promotes the new generation's DB rows;
// mediagc then collects the old generation and the old source blob. The
// progressive-original and download endpoints resolve the file row, so they
// serve the new source from the moment of the swap.
//
// Owner or (canManage) moderator/admin only. The video must be published with
// no replacement already in flight — the HTTP layer additionally guards the
// live-transcode-job and active-replace-session states; here the state gate is
// ErrReplaceConflict. Scan-policy note: an unscannable file is REJECTED under
// both fail-closed and quarantine modes (quarantining a published video would
// unpublish it — not a replacement semantic); fail-open proceeds with a loud
// log, mirroring Process. Thumbnails and captions are deliberately left
// untouched (they may be creator-authored); the storyboard is regenerated
// best-effort since a stale seek-preview would show the previous content.
// Quota accounting (total + rolling daily ledger) is attributed to the video's
// OWNER — storage usage always aggregates against the owning account — even
// when a privileged actor performs the replacement.
func (s *Service) ReplaceSource(ctx context.Context, actorID, videoID uuid.UUID, in UploadInput, canManage bool) (sqlcgen.Video, sqlcgen.VideoFile, error) {
	if s.blobs == nil {
		return sqlcgen.Video{}, sqlcgen.VideoFile{}, ErrStorageUnavailable
	}
	v, err := s.GetByID(ctx, videoID)
	if err != nil {
		return sqlcgen.Video{}, sqlcgen.VideoFile{}, err
	}
	if v.OwnerID != actorID && !canManage {
		return sqlcgen.Video{}, sqlcgen.VideoFile{}, ErrForbidden
	}
	if v.State != "published" {
		return sqlcgen.Video{}, sqlcgen.VideoFile{}, ErrReplaceConflict
	}
	ext, ok := s.acceptedExt(in.Filename)
	if !ok {
		if ctExt, ctOK := extForContentType(in.ContentType); ctOK {
			ext, ok = AcceptedVideoExtGated("x"+ctExt, s.additionalExtsAllowed())
		}
	}
	if !ok {
		return sqlcgen.Video{}, sqlcgen.VideoFile{}, ErrUnsupportedMedia
	}

	// Next source version: current version + 1, parsed from the current
	// original's key (a published video always has one; a missing row — e.g. a
	// GC'd source — starts the versioned scheme at 1).
	version := 1
	// priorSum is the digest of the source being replaced, kept for the ledger
	// below: the finalize worker retries a replace-purpose session, so a failure
	// after the swap would otherwise bill the owner again on the next attempt.
	//
	// Same posture as AttachOriginal, and here it protects the KEY as well as the
	// ledger: falling back to version 1 on an error we cannot interpret would
	// write over the generation this video is currently serving.
	priorSum := ""
	switch cur, cerr := s.repo.GetVideoFileByKind(ctx, sqlcgen.GetVideoFileByKindParams{VideoID: videoID, Kind: "original"}); {
	case cerr == nil:
		version = media.OriginalKeyVersion(cur.StorageKey) + 1
		priorSum = cur.Sha256
	case !errors.Is(cerr, pgx.ErrNoRows):
		return sqlcgen.Video{}, sqlcgen.VideoFile{}, cerr
	}
	key := media.OriginalVideoKey(videoID, version, ext)
	size, sum, err := storage.PutSizedHashed(ctx, s.blobs, key, in.Reader, storage.SizeUnknown)
	if err != nil {
		return sqlcgen.Video{}, sqlcgen.VideoFile{}, err
	}
	// reject drops the not-yet-referenced new blob and refuses the replacement;
	// the video and its current source stay fully intact.
	reject := func(reason string) (sqlcgen.Video, sqlcgen.VideoFile, error) {
		_ = s.blobs.Delete(ctx, key)
		return sqlcgen.Video{}, sqlcgen.VideoFile{}, &ReplaceRejectedError{Reason: reason}
	}

	// Malware scan first (same fail-closed posture as Process; quarantine mode
	// rejects here — see the method doc).
	if s.scanner != nil {
		clean, serr := s.scanner.Scan(ctx, key)
		switch {
		case errors.Is(serr, media.ErrScanLimit):
			s.auditMalwareRejected(ctx, videoID, "scan_limit")
			return reject(SafetyScanRejectedMessage)
		case serr != nil:
			if s.scanMode == ScanModeFailOpen {
				slog.WarnContext(ctx, "malware scan failed; accepting replacement anyway (MALWARE_SCAN_MODE=fail-open)",
					"video_id", videoID.String(), "error", serr.Error())
				s.auditMalwareSkipped(ctx, videoID)
			} else {
				s.auditMalwareRejected(ctx, videoID, "scan_error")
				return reject(SafetyScanRejectedMessage)
			}
		case !clean:
			s.auditMalwareRejected(ctx, videoID, "infected")
			// The SAME neutral sentence as the upload and import paths. It used
			// to say "the file failed the malware scan", which told the creator
			// more than the upload path did and told an attacker their probe
			// worked.
			return reject(SafetyScanRejectedMessage)
		}
	}
	// Probe: the replacement must be playable media (when a prober is wired;
	// without one the extension gate is the only validation, as at publish).
	durationHint := 0
	var md media.Metadata
	probed := false
	audioOnly := false
	if s.prober != nil {
		md, err = s.prober.Probe(ctx, key)
		if err != nil {
			return reject("the file is not a playable video")
		}
		durationHint = md.DurationSeconds
		audioOnly = md.AudioOnly()
		probed = true
	}

	// The swap: from here the new source is the video's original. Downloads and
	// progressive playback follow the file row immediately; HLS keeps serving
	// the previous generation until the re-transcode promotes the new one.
	//
	// One statement, and only while the video still belongs to the owner it had
	// when this replacement began (v.OwnerID): ownership is derived from the
	// channel, and an accepted ownership change can land while the file is
	// stored, scanned and probed. Then nothing is swapped, the new blob is
	// dropped like any other refused replacement, and the caller sees
	// ErrReplaceConflict.
	file, err := s.repo.SwapVideoOriginalIfOwner(ctx, sqlcgen.SwapVideoOriginalIfOwnerParams{
		VideoID:      videoID,
		OwnerID:      v.OwnerID,
		StorageKey:   key,
		ContentType:  strings.TrimSpace(in.ContentType),
		OriginalName: strings.TrimSpace(in.Filename),
		SizeBytes:    size,
		Sha256:       sum,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		_ = s.blobs.Delete(ctx, key)
		return sqlcgen.Video{}, sqlcgen.VideoFile{}, ErrReplaceConflict
	}
	if err != nil {
		return sqlcgen.Video{}, sqlcgen.VideoFile{}, err
	}
	// The swap is committed: /original and /download/original now answer with
	// the new file, while a shared cache still holds the superseded one under
	// those same two URLs (the storage key is versioned, the ROUTE is not).
	// Fired here rather than at the end because every step below can return an
	// error without undoing the swap, and a replacement that half-failed has
	// still changed what the route serves.
	//
	// The fence is the row as it stands NOW, not v: storing, scanning and
	// probing a large replacement takes minutes, and a video made public in
	// that window has been handing the OLD original to the edge ever since.
	// (The opposite flip needs nothing here — leaving public purges the whole
	// video on its own.) A failed re-read falls back to v rather than to
	// silence: a purge for a video no edge holds costs two calls, a skipped
	// one costs an hour of stale bytes.
	fence := v
	if now, rerr := s.GetByID(ctx, videoID); rerr == nil {
		fence = now
	}
	s.fireMediaReplaced(ctx, videoID, "original", "", fence.Privacy, fence.State)
	if probed {
		if _, err := s.repo.UpsertVideoMetadata(ctx, metadataParams(videoID, md)); err != nil {
			return sqlcgen.Video{}, sqlcgen.VideoFile{}, err
		}
	}
	// Daily-quota ledger (W7 convention): replacement bytes count against the
	// OWNER's rolling window like any other stored original. Best-effort, and
	// once per stored original — a retry of a replace-purpose finalize job that
	// already swapped in these exact bytes must not bill them twice.
	s.billStoredOriginal(ctx, v.OwnerID, priorSum, sum, size)
	// Storyboard regeneration is best-effort and honors the runtime
	// storyboards_enabled gate; the (possibly creator-picked) thumbnail is
	// deliberately kept.
	if !audioOnly && s.storyboarder != nil && (s.storyboardGate == nil || s.storyboardGate()) {
		s.generateStoryboard(ctx, videoID, key, durationHint)
	}
	// The video row itself is unchanged apart from updated_at; re-assert the
	// published state to bump it and return the row.
	updated, err := s.repo.SetVideoState(ctx, sqlcgen.SetVideoStateParams{ID: videoID, State: "published"})
	if err != nil {
		return sqlcgen.Video{}, sqlcgen.VideoFile{}, err
	}
	// Update hooks: federation fans an Update{Video} out to remote followers
	// (duration/metadata changed), the IPFS mirror re-evaluates its pins. v is
	// the row as it stood BEFORE the replacement, which is what says whether a
	// peer was ever sent this video.
	wasFederated := v.Privacy == "public" && v.State == "published"
	for _, hook := range s.onUpdate {
		hook(ctx, videoID, wasFederated)
	}
	return updated, file, nil
}

// auditMalwareRejected records (best-effort) that the malware scanner kept an
// upload out of the published state. The outcome is a staff-only class; the
// reason carries only the safe video id, the outcome, and the applied policy —
// never the scanned bytes or any file content. A no-op when no auditor is wired.
func (s *Service) auditMalwareRejected(ctx context.Context, videoID uuid.UUID, outcome string) {
	if s.auditor == nil {
		return
	}
	policy := string(s.scanMode)
	if policy == "" {
		policy = string(ScanModeFailClosed)
	}
	_ = s.auditor.Record(ctx, audit.Event{
		Action: observability.ActionUploadMalwareRejected,
		Result: observability.ResultFailure,
		Actor:  audit.ActorSnapshot{Kind: "system"},
		Reason: "video=" + videoID.String() + " outcome=" + outcome + " policy=" + policy,
	})
}

// dropRejectedOriginal removes the stored original of a video the scanner
// declared infected: first the video_files row (which is what every download
// surface reads), then the object. Best-effort in both halves — the video is
// already 'failed', and a storage hiccup must not turn a rejection into an
// error the caller would retry.
func (s *Service) dropRejectedOriginal(ctx context.Context, videoID uuid.UUID, originalKey string) {
	if err := s.repo.DeleteVideoFilesByVideoAndKind(ctx, sqlcgen.DeleteVideoFilesByVideoAndKindParams{
		VideoID: videoID,
		Kind:    "original",
	}); err != nil {
		slog.WarnContext(ctx, "could not drop the file row of a malware-rejected original",
			"video_id", videoID.String(), "error", err.Error())
	}
	if s.blobs == nil {
		return
	}
	if err := s.blobs.Delete(ctx, originalKey); err != nil {
		slog.WarnContext(ctx, "could not delete the stored bytes of a malware-rejected original",
			"video_id", videoID.String(), "error", err.Error())
	}
}

// Process finalises a processing video: it probes the stored original and moves
// the video to published on success or failed on a probe error. When no prober
// is configured the original is trusted (the extension allow-list already
// gated the upload) and the video is published directly. This is the seam the
// transcode pipeline grows into; for now it is the synchronous step the upload
// handler runs after AttachOriginal. originalKey is the stored object's key.
//
// It does not re-check ownership — callers invoke it only after AttachOriginal
// has authorised the upload.
func (s *Service) Process(ctx context.Context, videoID uuid.UUID, originalKey string) (sqlcgen.Video, error) {
	return s.process(ctx, videoID, originalKey, nil)
}

func (s *Service) process(ctx context.Context, videoID uuid.UUID, originalKey string, recovery *retainedSource) (sqlcgen.Video, error) {
	state := "published"
	durationHint := 0
	// scanQuarantine records that the scan could not complete and MALWARE_SCAN_MODE
	// is 'quarantine' — the finished upload is parked for moderator review below
	// (after probe/thumbnail so the reviewer has metadata) rather than published.
	scanQuarantine := false
	// scanRejected is set when the scanner (not the prober) is what failed the
	// video. It is returned to the caller as a TERMINAL error alongside the
	// persisted row so the upload session and the import job can show the
	// creator why — A28 measured both settling as success with an empty reason.
	var scanRejected *MalwareRejectedError
	if s.scanner != nil {
		clean, err := s.scanner.Scan(ctx, originalKey)
		switch {
		case errors.Is(err, media.ErrScanLimit):
			// An explicit resource limit never authorizes publication or a
			// moderation override. Keep the owner's existing private original.
			state = "failed"
			scanRejected = &MalwareRejectedError{Outcome: "scan_limit"}
			s.auditMalwareRejected(ctx, videoID, "scan_limit")
		case err != nil:
			// The scan could not complete — MALWARE_SCAN_MODE decides.
			switch s.scanMode {
			case ScanModeFailOpen:
				// Publish anyway, but log loudly: the upload is unscanned. Not a
				// rejection (the video publishes) — and yet it IS the security
				// event of the run, so it gets its own audit row. Without one an
				// operator who ran fail-open through an outage has no durable
				// record of which media went out unscanned.
				slog.WarnContext(ctx, "malware scan failed; publishing anyway (MALWARE_SCAN_MODE=fail-open)",
					"video_id", videoID.String(), "error", err.Error())
				s.auditMalwareSkipped(ctx, videoID)
			case ScanModeQuarantine:
				scanQuarantine = true
				s.auditMalwareRejected(ctx, videoID, "scan_error")
			default: // fail-closed
				state = "failed"
				scanRejected = &MalwareRejectedError{Outcome: "scan_error"}
				s.auditMalwareRejected(ctx, videoID, "scan_error")
			}
		case !clean:
			// Infected media ALWAYS fails, regardless of mode.
			state = "failed"
			scanRejected = &MalwareRejectedError{Outcome: "infected"}
			s.auditMalwareRejected(ctx, videoID, "infected")
			// …and its bytes go with it. Failing the state alone left the
			// video_files row and the stored object in place, so the owner's
			// download listing still advertised the infected original and
			// GET /videos/{id}/download/original still served it (to a
			// moderator/admin too) — "never publish or link rejected bytes"
			// with the link still live. ReplaceSource has always dropped the
			// rejected candidate; this is the same posture on first upload.
			//
			// Only for INFECTED. An unscannable file is not proven bad, and
			// under quarantine mode a moderator has to be able to review it,
			// so both of those keep their bytes.
			if recovery != nil {
				if err := recovery.queries.DetachInfectedRetainedFile(ctx, recovery.job); err != nil {
					return sqlcgen.Video{}, err
				}
				return sqlcgen.Video{}, scanRejected
			}
			s.dropRejectedOriginal(ctx, videoID, originalKey)
		}
	}
	audioOnly := false
	if state == "published" && recovery != nil {
		if _, err := recovery.queries.GetCurrentRetainedScanRecovery(ctx, recovery.job); err != nil {
			return sqlcgen.Video{}, err
		}
	}
	if state == "published" && s.prober != nil {
		md, err := s.prober.Probe(ctx, originalKey)
		if err != nil {
			state = "failed"
		} else {
			audioOnly = md.AudioOnly()
			durationHint = md.DurationSeconds
			if _, err := s.repo.UpsertVideoMetadata(ctx, metadataParams(videoID, md)); err != nil {
				return sqlcgen.Video{}, err
			}
		}
	}
	// An audio-only source has no frame to grab: running ffmpeg for a poster or
	// a sprite sheet would only fail and be swallowed, so skip it. The video is
	// published with no poster (the UI falls back to the channel avatar/placeholder).
	if state == "published" && s.thumbnailer != nil && !audioOnly {
		// Thumbnail generation is best-effort: a failure must not block publish.
		s.generateThumbnail(ctx, videoID, originalKey, durationHint)
	}
	if state == "published" && !audioOnly && s.storyboarder != nil && (s.storyboardGate == nil || s.storyboardGate()) {
		// Storyboard generation is best-effort: a failure must not block publish.
		// The gate is the runtime storyboards_enabled toggle (config-parity W8);
		// already stored storyboards keep serving when it is off.
		s.generateStoryboard(ctx, videoID, originalKey, durationHint)
	}
	if state == "published" {
		// A scan error under MALWARE_SCAN_MODE=quarantine parks the upload for
		// moderator review (the existing quarantine queue) instead of publishing.
		// No hooks fire — a moderator approve/reject runs the publish transition.
		if scanQuarantine {
			return s.parkQuarantined(ctx, videoID)
		}
		// Quarantine hold (§11): with QUARANTINE_NEW_UPLOADS on, a non-privileged
		// owner's finished upload parks in 'quarantined' before any scheduled hold
		// (moderation trumps scheduling). No hooks fire — approval publishes
		// through the same transition below. Fail-closed: an unreadable gate
		// quarantines rather than silently publishing past moderation.
		if s.quarantineNewUploads != nil && s.quarantineNewUploads() {
			if requires, qerr := s.repo.UploadRequiresQuarantine(ctx, videoID); qerr != nil || requires {
				return s.parkQuarantined(ctx, videoID)
			}
		}
		v, gerr := s.GetByID(ctx, videoID)
		// Scheduled-publish hold (§17): a future publish_at parks the processed
		// video in 'scheduled' instead of publishing. No hooks fire yet — the
		// sweeper (PublishDue) runs them when the video comes due, through the
		// same publish transition below. publish_at takes precedence over the
		// publish-after-transcode flag (v1 scope: no combined time+transcode gate).
		if gerr == nil && v.PublishAt.Valid && v.PublishAt.Time.After(time.Now()) {
			return s.repo.SetVideoState(ctx, sqlcgen.SetVideoStateParams{ID: videoID, State: "scheduled"})
		}
		// Publish-after-transcode hold: enqueue the transcode FIRST (publish()
		// normally fires this hook; we are deliberately NOT publishing yet), then
		// park the video in 'transcoding' — hidden from every public surface,
		// which all filter on state='published' — only if a live job verifiably
		// exists. An enqueue failure, or the runtime transcoding gate flipping
		// off between the readiness check and the enqueue, publishes immediately
		// instead: a video must never strand behind a hold that nothing will
		// release. The release paths (completion hook, terminal-failure hook,
		// stuck sweeper) publish it when the transcode finishes.
		if gerr == nil && v.PublishAfterTranscode && s.transcodeWillRun != nil && s.transcodeWillRun() && s.onTranscode != nil {
			if recovery != nil {
				// Claim the hold on the still-eligible draft before any HLS job
				// can start. The usual release path handles an empty queue.
				held, err := s.repo.SetVideoState(ctx, sqlcgen.SetVideoStateParams{ID: videoID, State: "transcoding"})
				if err != nil {
					return sqlcgen.Video{}, err
				}
				s.onTranscode(ctx, videoID, originalKey)
				if s.hasLiveTranscodeJob != nil && !s.hasLiveTranscodeJob(ctx, videoID) {
					err = s.ReleaseTranscodeHold(ctx, videoID)
				}
				return held, err
			}
			s.onTranscode(ctx, videoID, originalKey)
			if s.hasLiveTranscodeJob == nil || s.hasLiveTranscodeJob(ctx, videoID) {
				return s.enterTranscodeHold(ctx, videoID)
			}
			// The enqueue did not stick — fall through to publish(). Its own
			// transcode-enqueue re-fire is an idempotent no-op for a job that DID
			// land, or a retry for one that failed.
		}
		return s.publish(ctx, videoID, originalKey)
	}
	v, err := s.repo.SetVideoState(ctx, sqlcgen.SetVideoStateParams{ID: videoID, State: state})
	if err != nil {
		return v, err
	}
	// The row is already persisted as 'failed'; the error is the REPORT, not a
	// signal that the state write failed. Callers that only care about the row
	// (the transcode/replay paths) may ignore it; the two ingestion pipelines
	// use it to write the creator's sentence and to stop retrying — a scanner
	// verdict does not change on attempt five.
	if scanRejected != nil {
		return v, scanRejected
	}
	return v, nil
}

// auditMalwareSkipped records (best-effort) that a file was published WITHOUT
// being scanned because the scan could not complete under MALWARE_SCAN_MODE=
// fail-open. The reason carries the safe video id, a reason CLASS and the
// policy — never the scanner's error string, which embeds CLAMAV_ADDR.
func (s *Service) auditMalwareSkipped(ctx context.Context, videoID uuid.UUID) {
	if s.auditor == nil {
		return
	}
	_ = s.auditor.Record(ctx, audit.Event{
		Action:       observability.ActionUploadMalwareSkipped,
		Result:       observability.ResultFailure,
		Actor:        audit.ActorSnapshot{Kind: "system"},
		Reason:       "video=" + videoID.String() + " reason=scanner_unavailable policy=" + string(ScanModeFailOpen),
		ResourceType: "video",
		ResourceID:   videoID.String(),
	})
}

// publish is THE publish transition: it flips the state and fires the
// federation-announce and transcode-enqueue hooks. Both Process (immediate
// publish) and PublishDue (scheduled publish coming due) run through it, so
// scheduled videos get the exact same side effects as direct ones. (Releasing a
// publish-after-transcode hold takes the separate CAS path in
// ReleaseTranscodeHold: same publish hooks, no transcode re-enqueue.)
func (s *Service) publish(ctx context.Context, videoID uuid.UUID, originalKey string) (sqlcgen.Video, error) {
	v, err := s.repo.SetVideoState(ctx, sqlcgen.SetVideoStateParams{ID: videoID, State: "published"})
	if err == nil && v.State == "published" {
		for _, hook := range s.onPublish {
			hook(ctx, videoID)
		}
		// Best-effort HLS transcode enqueue: only after a successful publish (a
		// failed scan/probe never reaches here) and never able to block it.
		if s.onTranscode != nil {
			s.onTranscode(ctx, videoID, originalKey)
		}
	}
	return v, err
}

// enterTranscodeHold parks a video in the 'transcoding' publish-after-transcode
// hold, then immediately re-checks for a live job: the transcode may have raced
// to completion between the caller's live-job check and the hold write — its
// completion hook saw a non-held state and no-op'd — so without this re-check
// the video would sit stranded until the stuck sweeper. When no job remains the
// hold is released on the spot (the CAS in ReleaseTranscodeHold keeps a
// concurrent release from double-firing hooks).
func (s *Service) enterTranscodeHold(ctx context.Context, videoID uuid.UUID) (sqlcgen.Video, error) {
	held, err := s.repo.SetVideoState(ctx, sqlcgen.SetVideoStateParams{ID: videoID, State: "transcoding"})
	if err != nil {
		return held, err
	}
	if s.hasLiveTranscodeJob != nil && !s.hasLiveTranscodeJob(ctx, videoID) {
		if rerr := s.ReleaseTranscodeHold(ctx, videoID); rerr == nil {
			held.State = "published"
		}
	}
	return held, nil
}

// ReleaseTranscodeHold publishes a video held in the 'transcoding' state
// (publish-after-transcode) so the federation/ATProto/search/IPFS publish hooks
// fire at true publish time. The transition is a CAS — state flips to published
// only WHERE it is still 'transcoding', and the hooks fire only when this call
// won that transition — so the concurrent release triggers (completion hook,
// terminal-failure hook, stuck sweeper, PATCH flag-off) publish exactly once.
// A no-op (nil) for a video in any other state, including one already released
// by a racer. The transcode-enqueue hook is deliberately NOT re-fired: the
// transcode already ran while the video was held.
func (s *Service) ReleaseTranscodeHold(ctx context.Context, videoID uuid.UUID) error {
	n, err := s.repo.PublishTranscodingVideo(ctx, videoID)
	if err != nil {
		return err
	}
	if n == 0 {
		return nil // not held, or a concurrent release won the CAS
	}
	for _, hook := range s.onPublish {
		hook(ctx, videoID)
	}
	return nil
}

// ReleaseStuckTranscodeHolds is the safety-net sweeper: it publishes videos that
// have been parked in the 'transcoding' hold longer than olderThan (a crashed
// worker or a lost job), releasing each through ReleaseTranscodeHold. Returns how
// many were released; a per-video failure is skipped so the next sweep retries.
func (s *Service) ReleaseStuckTranscodeHolds(ctx context.Context, olderThan time.Duration, limit int32) (int, error) {
	ids, err := s.repo.ListStuckTranscodingVideos(ctx, sqlcgen.ListStuckTranscodingVideosParams{
		Cutoff:      time.Now().Add(-olderThan),
		ResultLimit: limit,
	})
	if err != nil {
		return 0, err
	}
	released := 0
	for _, id := range ids {
		if err := s.ReleaseTranscodeHold(ctx, id); err == nil {
			released++
		}
	}
	return released, nil
}

// QuarantinedVideo is a queue entry in the moderation quarantine review list:
// the held video with its owning channel and account.
type QuarantinedVideo struct {
	ID                 uuid.UUID
	Title              string
	Privacy            string
	State              string
	ChannelHandle      string
	ChannelDisplayName string
	OwnerUsername      string
	CreatedAt          time.Time
}

// ListQuarantined returns quarantined videos newest first for the moderation
// queue. The caller clamps limit/offset.
func (s *Service) ListQuarantined(ctx context.Context, limit, offset int32) ([]QuarantinedVideo, int64, error) {
	rows, err := s.repo.ListQuarantinedVideos(ctx, sqlcgen.ListQuarantinedVideosParams{
		ResultLimit:  limit,
		ResultOffset: offset,
	})
	if err != nil {
		return nil, 0, err
	}
	total, err := s.repo.CountQuarantinedVideos(ctx)
	if err != nil {
		return nil, 0, err
	}
	items := make([]QuarantinedVideo, 0, len(rows))
	for _, r := range rows {
		items = append(items, QuarantinedVideo{
			ID:                 r.ID,
			Title:              r.Title,
			Privacy:            r.Privacy,
			State:              r.State,
			ChannelHandle:      r.ChannelHandle,
			ChannelDisplayName: r.ChannelDisplayName,
			OwnerUsername:      r.OwnerUsername,
			CreatedAt:          r.CreatedAt,
		})
	}
	return items, total, nil
}

// ApproveQuarantined releases a quarantined video through THE publish
// transition, so the federation-announce and transcode-enqueue hooks fire at
// approval time exactly as they would on a direct publish. Unknown id →
// ErrNotFound; a video in any other state → ErrNotQuarantined (approval is not
// a general-purpose publish button).
func (s *Service) ApproveQuarantined(ctx context.Context, videoID uuid.UUID) (sqlcgen.Video, error) {
	v, err := s.GetByID(ctx, videoID)
	if err != nil {
		return sqlcgen.Video{}, err
	}
	if v.State != "quarantined" {
		return sqlcgen.Video{}, ErrNotQuarantined
	}
	// A quarantined video always has a stored original (it finished processing
	// before the hold) — same invariant the scheduled sweeper relies on.
	f, err := s.repo.GetVideoFileByKind(ctx, sqlcgen.GetVideoFileByKindParams{VideoID: videoID, Kind: "original"})
	if err != nil {
		return sqlcgen.Video{}, err
	}
	return s.publish(ctx, videoID, f.StorageKey)
}

// RejectQuarantined fails a quarantined video (it never publishes; no hooks
// fire). The caller records the moderator's reason in the audit trail and
// notifies the owner. Returns the video row (with owner id) so the caller can
// address that notification. Unknown id → ErrNotFound; any other state →
// ErrNotQuarantined.
func (s *Service) RejectQuarantined(ctx context.Context, videoID, moderatorID uuid.UUID, note string) (sqlcgen.GetVideoByIDRow, error) {
	v, err := s.GetByID(ctx, videoID)
	if err != nil {
		return sqlcgen.GetVideoByIDRow{}, err
	}
	if v.State != "quarantined" {
		return sqlcgen.GetVideoByIDRow{}, ErrNotQuarantined
	}
	if _, err := s.repo.SetVideoState(ctx, sqlcgen.SetVideoStateParams{ID: videoID, State: "failed"}); err != nil {
		return sqlcgen.GetVideoByIDRow{}, err
	}
	// The moderator's note (migration 0130). Recorded AFTER the state change so
	// a storage failure here cannot leave a rejection note on a still-quarantined
	// video, and NOT best-effort: the note is the only explanation the creator
	// will ever get, so losing it silently is the defect this closes. It is
	// moderation-domain state, deliberately not an audit record — audit_log
	// keeps the classification only, because free-form prose can carry PII.
	if err := s.repo.RecordVideoRejection(ctx, sqlcgen.RecordVideoRejectionParams{
		VideoID: videoID, Note: note, RejectedBy: pgconv.UUID(moderatorID),
	}); err != nil {
		return sqlcgen.GetVideoByIDRow{}, err
	}
	v.State = "failed"
	return v, nil
}

// PublishDue transitions scheduled videos whose publish_at has arrived to
// published, through the same publish transition Process uses (federation
// announce + transcode enqueue hooks fire per video). It returns how many were
// published this pass; a per-video failure is skipped (the row stays
// 'scheduled', so the next sweep retries it) rather than aborting the batch.
func (s *Service) PublishDue(ctx context.Context, limit int32) (int, error) {
	rows, err := s.repo.ListDueScheduledVideos(ctx, limit)
	if err != nil {
		return 0, err
	}
	published := 0
	for _, r := range rows {
		if _, err := s.publish(ctx, r.ID, r.StorageKey); err == nil {
			published++
		}
	}
	return published, nil
}

// FileForView authorises serving a stored file of the given kind ("original",
// "thumbnail", …) for a video and returns it. Visibility is PrivacyAdmits:
// public/unlisted to anyone, internal to any signed-in account, private only to
// its owner; everyone else — and any video without a stored file of that kind —
// gets ErrNotFound so existence is not leaked.
func (s *Service) FileForView(ctx context.Context, videoID, viewerID uuid.UUID, authed bool, kind string) (sqlcgen.VideoFile, error) {
	v, err := s.GetByID(ctx, videoID)
	if err != nil {
		return sqlcgen.VideoFile{}, err // ErrNotFound
	}
	if !PrivacyAdmits(v.Privacy, authed, viewerID == v.OwnerID) {
		return sqlcgen.VideoFile{}, ErrNotFound
	}
	f, err := s.repo.GetVideoFileByKind(ctx, sqlcgen.GetVideoFileByKindParams{VideoID: videoID, Kind: kind})
	if err != nil {
		return sqlcgen.VideoFile{}, ErrNotFound
	}
	return f, nil
}

// RecordView counts a view of a published video, deduping per viewer within a
// window when a deduper is configured. Visibility is PrivacyAdmits (private →
// owner only, internal → signed-in only, else ErrNotFound). viewerKey identifies the viewer (already
// hashed by the caller). Non-published videos are a silent no-op (no error) so
// owner previews do not inflate counts. The deduper is best-effort: an error is
// treated as "count it".
func (s *Service) RecordView(ctx context.Context, videoID, viewerID uuid.UUID, authed bool, viewerKey string) error {
	return s.RecordViewGated(ctx, videoID, viewerID, authed, viewerKey, nil)
}

// RecordViewGated is RecordView with a gate consulted only for a view that
// passed the per-viewer dedupe, just before it is counted: a closed gate (false)
// drops the view. Federation uses it for a per-sender budget, so repeats from a
// viewer already counted never spend that budget. A nil gate is always open.
func (s *Service) RecordViewGated(ctx context.Context, videoID, viewerID uuid.UUID, authed bool, viewerKey string, gate func(context.Context) (bool, error)) error {
	v, err := s.GetByID(ctx, videoID)
	if err != nil {
		return err // ErrNotFound
	}
	if !PrivacyAdmits(v.Privacy, authed, viewerID == v.OwnerID) {
		return ErrNotFound
	}
	if v.State != "published" {
		return nil
	}
	if s.viewDeduper != nil {
		key := "view:" + videoID.String() + ":" + viewerKey
		if first, derr := s.viewDeduper.First(ctx, key, viewDedupeWindow); derr == nil && !first {
			return nil // already counted this viewer in the window
		}
	}
	if gate != nil {
		if open, err := gate(ctx); err != nil || !open {
			return err
		}
	}
	if _, err = s.repo.IncrementVideoViews(ctx, videoID); err != nil {
		return err
	}
	// The per-day rollup rides the same deduped write (§8 creator stats).
	return s.repo.IncrementVideoViewDay(ctx, videoID)
}

// Views returns a video's current view count (0 when none recorded).
func (s *Service) Views(ctx context.Context, videoID uuid.UUID) int64 {
	n, err := s.repo.GetVideoViews(ctx, videoID)
	if err != nil {
		return 0
	}
	return n
}

// HasThumbnail reports whether a poster image has been stored for the video.
func (s *Service) HasThumbnail(ctx context.Context, videoID uuid.UUID) bool {
	_, err := s.repo.GetVideoFileByKind(ctx, sqlcgen.GetVideoFileByKindParams{VideoID: videoID, Kind: "thumbnail"})
	return err == nil
}

// thumbnailReadCap bounds ReadThumbnail's in-memory read so a caller never loads
// an unexpectedly large blob. It is generous (5 MiB) so downstream callers (e.g.
// the ATProto embed's own ≤1 MiB rule) remain the authority on what to attach.
const thumbnailReadCap = 5 << 20

// ReadThumbnail returns a video's stored poster image bytes and content type, or
// ok=false when none exists (a missing thumbnail is not an error). It satisfies
// the atproto.Thumbnails seam without that package depending on the storage-key
// layout. The read is bounded at thumbnailReadCap.
func (s *Service) ReadThumbnail(ctx context.Context, videoID uuid.UUID) ([]byte, string, bool, error) {
	if s.blobs == nil {
		return nil, "", false, nil
	}
	f, err := s.repo.GetVideoFileByKind(ctx, sqlcgen.GetVideoFileByKindParams{VideoID: videoID, Kind: "thumbnail"})
	if err != nil {
		return nil, "", false, nil
	}
	rc, err := s.blobs.Open(ctx, f.StorageKey)
	if err != nil {
		return nil, "", false, nil
	}
	defer func() { _ = rc.Close() }()
	data, err := io.ReadAll(io.LimitReader(rc, thumbnailReadCap))
	if err != nil {
		return nil, "", false, err
	}
	ct := f.ContentType
	if ct == "" {
		ct = "image/jpeg"
	}
	return data, ct, true, nil
}

// generateThumbnail extracts a poster for the video and stores it as a
// kind="thumbnail" file, replacing any previous one. Best-effort: any failure
// is swallowed so it never blocks publishing.
func (s *Service) generateThumbnail(ctx context.Context, videoID uuid.UUID, originalKey string, durationHint int) {
	if s.blobs == nil {
		return
	}
	jpg, err := s.thumbnailer.Thumbnail(ctx, originalKey, durationHint)
	if err != nil || len(jpg) == 0 {
		return
	}
	body, err := s.generatedArtwork(ctx, videoID, originalKey, jpg)
	if err != nil {
		return
	}
	defer body.Close()
	key := thumbnailKey(videoID)
	_, sum, err := storage.PutSizedHashed(ctx, s.blobs, key, body, int64(len(jpg)))
	if err != nil {
		return
	}
	_ = s.repo.DeleteVideoFilesByVideoAndKind(ctx, sqlcgen.DeleteVideoFilesByVideoAndKindParams{VideoID: videoID, Kind: "thumbnail"})
	_, _ = s.repo.CreateVideoFile(ctx, sqlcgen.CreateVideoFileParams{
		VideoID:      videoID,
		Kind:         "thumbnail",
		StorageKey:   key,
		ContentType:  "image/jpeg",
		OriginalName: "thumbnail.jpg",
		SizeBytes:    int64(len(jpg)),
		Sha256:       sum,
	})
}

// HasStoryboard reports whether a storyboard sprite sheet has been stored for
// the video (a kind='storyboard' video_file).
func (s *Service) HasStoryboard(ctx context.Context, videoID uuid.UUID) bool {
	_, err := s.repo.GetVideoFileByKind(ctx, sqlcgen.GetVideoFileByKindParams{VideoID: videoID, Kind: "storyboard"})
	return err == nil
}

// generateStoryboard is the BEST-EFFORT face of GenerateStoryboard, for the
// publish paths (Process, ReplaceSource) where a missing seek preview must never
// stop a video going live. It exists only to make that swallow explicit at the
// call site; the work itself is GenerateStoryboard's and is not duplicated here.
func (s *Service) generateStoryboard(ctx context.Context, videoID uuid.UUID, originalKey string, durationHint int) {
	_ = s.GenerateStoryboard(ctx, videoID, originalKey, durationHint)
}

// GenerateStoryboard renders the seek-preview sprite sheet + WebVTT map for the
// video and stores them as kind='storyboard'/'storyboard_vtt' files, replacing
// any previous pair. durationHint (0 if unknown) is passed to the generator,
// which probes the source when it has nothing better.
//
// It reports WHY it could not, which is the whole reason it is separate from the
// unexported wrapper above. The publish paths genuinely do not care — a video
// with no storyboard is a video that plays — but the backfill worker
// (internal/storyboardbackfill) has to tell "the object store blipped, try again
// tomorrow" apart from "this source has no duration and never will", and it can
// only do that if the error survives. media.ErrNoMeasurableDuration is the
// permanent one; everything else is treated as retryable.
//
// Two callers, one implementation: nothing here may be copied into the backfill,
// because the pair of blob writes and the delete-then-insert of the two
// video_files rows is exactly the part that must not drift between the publish
// path and the repair path.
func (s *Service) GenerateStoryboard(ctx context.Context, videoID uuid.UUID, originalKey string, durationHint int) error {
	if s.blobs == nil {
		return ErrStorageUnavailable
	}
	if s.storyboarder == nil {
		return ErrStoryboarderUnavailable
	}
	sprite, vtt, err := s.storyboarder.Storyboard(ctx, originalKey, durationHint)
	if err != nil {
		return err
	}
	if len(sprite) == 0 || len(vtt) == 0 {
		// Not an error from the generator's point of view, but there is nothing to
		// store and the caller must not record a success.
		return fmt.Errorf("video: storyboard generator returned an empty sheet or map for %q", originalKey)
	}
	jpgKey := media.StoryboardKeyJPG(videoID)
	vttKey := media.StoryboardKeyVTT(videoID)
	// The pair replaces two stable keys. Validate both files before replacing
	// either, so a rejected map leaves the previous sprite and its map intact.
	image, err := s.generatedArtwork(ctx, videoID, originalKey, sprite)
	if err != nil {
		return err
	}
	defer image.Close()
	cues, err := s.generatedArtwork(ctx, videoID, originalKey, vtt)
	if err != nil {
		return err
	}
	defer cues.Close()
	_, spriteSum, err := storage.PutSizedHashed(ctx, s.blobs, jpgKey, image, int64(len(sprite)))
	if err != nil {
		return err
	}
	_, vttSum, err := storage.PutSizedHashed(ctx, s.blobs, vttKey, cues, int64(len(vtt)))
	if err != nil {
		return err
	}
	if err := s.repo.DeleteVideoFilesByVideoAndKind(ctx, sqlcgen.DeleteVideoFilesByVideoAndKindParams{VideoID: videoID, Kind: "storyboard"}); err != nil {
		return err
	}
	if err := s.repo.DeleteVideoFilesByVideoAndKind(ctx, sqlcgen.DeleteVideoFilesByVideoAndKindParams{VideoID: videoID, Kind: "storyboard_vtt"}); err != nil {
		return err
	}
	if _, err := s.repo.CreateVideoFile(ctx, sqlcgen.CreateVideoFileParams{
		VideoID:      videoID,
		Kind:         "storyboard",
		StorageKey:   jpgKey,
		ContentType:  "image/jpeg",
		OriginalName: "storyboard.jpg",
		SizeBytes:    int64(len(sprite)),
		Sha256:       spriteSum,
	}); err != nil {
		return err
	}
	if _, err := s.repo.CreateVideoFile(ctx, sqlcgen.CreateVideoFileParams{
		VideoID:      videoID,
		Kind:         "storyboard_vtt",
		StorageKey:   vttKey,
		ContentType:  "text/vtt",
		OriginalName: "storyboard.vtt",
		SizeBytes:    int64(len(vtt)),
		Sha256:       vttSum,
	}); err != nil {
		return err
	}
	// The sprite sheet is replaced in place at a stable URL and can therefore be
	// stale at a shared cache; the VTT map beside it cannot (its class is not
	// Redirectable, so it never leaves the origin). The video row is read here
	// rather than passed in because the three callers — the publish path, a
	// source replacement and the backfill worker — reach this from different
	// states, and one row read after two blob writes and an ffmpeg run is free.
	// A read failure means the fence cannot be applied, and no purge fires:
	// invalidating a poster this instance cannot prove was public is the one
	// error worth erring toward silence on.
	if v, gerr := s.GetByID(ctx, videoID); gerr == nil {
		s.fireMediaReplaced(ctx, videoID, "storyboard", "", v.Privacy, v.State)
	}
	return nil
}

// SetThumbnail stores a creator-supplied poster image for a video, replacing any
// previous (uploaded or auto-generated) thumbnail. Owner-only (non-owner →
// ErrForbidden, unknown id → ErrNotFound); a non-image extension → ErrUnsupportedMedia.
// It does not change the video's state — a thumbnail can be set at any point. The
// blob is stored at the deterministic thumbnail key, so exactly one poster exists
// and the GET /thumbnail endpoint serves it with the content type derived here.
func (s *Service) SetThumbnail(ctx context.Context, ownerID, videoID uuid.UUID, in UploadInput) (sqlcgen.VideoFile, error) {
	if s.blobs == nil {
		return sqlcgen.VideoFile{}, ErrStorageUnavailable
	}
	v, err := s.GetByID(ctx, videoID)
	if err != nil {
		return sqlcgen.VideoFile{}, err
	}
	if v.OwnerID != ownerID {
		return sqlcgen.VideoFile{}, ErrForbidden
	}
	contentType, ok := media.ContentTypeForImageExt(in.Filename)
	if !ok {
		return sqlcgen.VideoFile{}, ErrUnsupportedMedia
	}

	return s.replacePoster(ctx, v, in.Reader, storage.SizeUnknown, contentType, strings.TrimSpace(in.Filename))
}

// replacePoster swaps a video's poster for body: delete the row, write the
// object at the deterministic thumbnail key, insert the new row — and tell the
// replacement hooks which bytes that DISPLACED.
//
// The three writes share no transaction (the object store cannot join one), so
// the invalidation has to be right at every place the sequence can stop:
//
//   - THE DISPLACED VERSION IS THE DELETE'S OWN ANSWER (RETURNING sha256), not
//     a read made ahead of it. Two concurrent replacements that both read first
//     both report the same old version, and the one written in between is
//     erased with nobody having named it; a delete reports each row exactly
//     once, to whichever call removed it. A lock would serialise the calls
//     instead, but would have to be held across the object Put, and nothing
//     else in this service holds a database lock across a storage write.
//   - A WRITE THAT FAILS AFTER THE DELETE STILL INVALIDATES. The delete has
//     committed: the origin now answers 404 while a shared cache keeps serving
//     the old poster, so returning the error alone would strand it there.
//   - A DELETE THAT ERRORS HAS AN UNKNOWN OUTCOME (it may have been applied
//     before the connection dropped). That is logged rather than read as
//     "nothing was displaced", and the bare URL — which needs no version to
//     name — is invalidated regardless. Purging a poster that turns out to be
//     unchanged costs one refetch; the reverse costs a stale image.
//
// On success the hook fires even when no row was displaced: a first poster
// replaces whatever the bare URL answered before it.
func (s *Service) replacePoster(ctx context.Context, v sqlcgen.GetVideoByIDRow, body io.Reader, size int64, contentType, name string) (sqlcgen.VideoFile, error) {
	displaced, err := s.repo.DeleteVideoFilesByVideoAndKindReturningSHA256(ctx, sqlcgen.DeleteVideoFilesByVideoAndKindReturningSHA256Params{
		VideoID: v.ID,
		Kind:    "thumbnail",
	})
	if err != nil {
		slog.WarnContext(ctx, "could not delete the poster row being replaced; invalidating its unversioned URL only",
			"video_id", v.ID.String(), "error", err)
		s.fireMediaReplaced(ctx, v.ID, "thumbnail", "", v.Privacy, v.State)
		return sqlcgen.VideoFile{}, err
	}
	file, err := s.storePoster(ctx, v.ID, body, size, contentType, name)
	if err != nil {
		if len(displaced) > 0 {
			s.firePosterDisplaced(ctx, v, displaced)
		}
		return sqlcgen.VideoFile{}, err
	}
	// CONVERGE: a replacement that interleaved with this one may have inserted a
	// row after our delete, which nothing read. Remove every row but ours and
	// report their versions with the rest.
	if others, oerr := s.repo.DeleteOtherVideoFilesByKindReturningSHA256(ctx, sqlcgen.DeleteOtherVideoFilesByKindReturningSHA256Params{
		VideoID: v.ID, Kind: "thumbnail", CreatedAt: file.CreatedAt, FileID: file.ID,
	}); oerr != nil {
		slog.WarnContext(ctx, "could not remove other poster rows after a replacement",
			"video_id", v.ID.String(), "error", oerr)
	} else {
		displaced = append(displaced, others...)
	}
	// AFTER the write commits, never before: a purge that raced the write would
	// evict a copy and let the origin repopulate it from bytes that had not
	// changed yet.
	s.firePosterDisplaced(ctx, v, displaced)
	return file, nil
}

// storePoster writes the poster object and records its row.
func (s *Service) storePoster(ctx context.Context, videoID uuid.UUID, body io.Reader, size int64, contentType, name string) (sqlcgen.VideoFile, error) {
	key := thumbnailKey(videoID)
	size, sum, err := storage.PutSizedHashed(ctx, s.blobs, key, body, size)
	if err != nil {
		return sqlcgen.VideoFile{}, err
	}
	return s.repo.CreateVideoFile(ctx, sqlcgen.CreateVideoFileParams{
		VideoID:      videoID,
		Kind:         "thumbnail",
		StorageKey:   key,
		ContentType:  contentType,
		OriginalName: name,
		SizeBytes:    size,
		Sha256:       sum,
	})
}

// firePosterDisplaced reports a poster replacement once per distinct version
// among the rows it removed — more than one only when concurrent replacements
// each left a row, since nothing makes (video_id, kind) unique — or once with
// no version when none of them carried a usable hash.
func (s *Service) firePosterDisplaced(ctx context.Context, v sqlcgen.GetVideoByIDRow, sha256s []string) {
	seen := map[string]bool{}
	for _, sum := range sha256s {
		version := mediaroute.ThumbnailVersion(sum)
		if version == "" || seen[version] {
			continue
		}
		seen[version] = true
		s.fireMediaReplaced(ctx, v.ID, "thumbnail", version, v.Privacy, v.State)
	}
	if len(seen) == 0 {
		s.fireMediaReplaced(ctx, v.ID, "thumbnail", "", v.Privacy, v.State)
	}
}

// SetThumbnailFromFrame extracts the exact frame at atSeconds from the video's
// processed original and stores it as the poster, replacing any previous (uploaded
// or auto-generated) thumbnail (UPLOAD-04 / W2.C5). Owner-only (non-owner →
// ErrForbidden, unknown id → ErrNotFound). It requires a processed original — a
// stored original AND a probed positive duration — else ErrNoProcessedOriginal
// (409). atSeconds must lie in the half-open interval [0, duration) else
// ErrThumbnailOutOfRange (422). Frame extraction needs an ffmpeg-backed
// thumbnailer; without one it returns ErrThumbnailUnavailable (503). The frame is
// stored at the deterministic thumbnail key so exactly one poster exists and GET
// /thumbnail serves it. Unlike SetThumbnail, it does not change the video's state.
func (s *Service) SetThumbnailFromFrame(ctx context.Context, ownerID, videoID uuid.UUID, atSeconds float64) (sqlcgen.VideoFile, error) {
	if s.blobs == nil {
		return sqlcgen.VideoFile{}, ErrStorageUnavailable
	}
	if s.thumbnailer == nil {
		return sqlcgen.VideoFile{}, ErrThumbnailUnavailable
	}
	v, err := s.GetByID(ctx, videoID)
	if err != nil {
		return sqlcgen.VideoFile{}, err
	}
	if v.OwnerID != ownerID {
		return sqlcgen.VideoFile{}, ErrForbidden
	}
	// A frame-pick needs a processed original: the stored source to extract from
	// and a probed duration to bound the timestamp. Either missing → 409.
	orig, err := s.repo.GetVideoFileByKind(ctx, sqlcgen.GetVideoFileByKindParams{VideoID: videoID, Kind: "original"})
	if err != nil {
		return sqlcgen.VideoFile{}, ErrNoProcessedOriginal
	}
	md, ok, err := s.GetMetadata(ctx, videoID)
	if err != nil {
		return sqlcgen.VideoFile{}, err
	}
	if !ok || md.DurationSeconds == nil || *md.DurationSeconds <= 0 {
		return sqlcgen.VideoFile{}, ErrNoProcessedOriginal
	}
	if atSeconds < 0 || atSeconds >= float64(*md.DurationSeconds) {
		return sqlcgen.VideoFile{}, ErrThumbnailOutOfRange
	}

	jpg, err := s.thumbnailer.ThumbnailAt(ctx, orig.StorageKey, atSeconds)
	if err != nil {
		return sqlcgen.VideoFile{}, err
	}
	if len(jpg) == 0 {
		return sqlcgen.VideoFile{}, errors.New("video: frame extraction produced no image")
	}
	body, err := s.generatedArtwork(ctx, videoID, orig.StorageKey, jpg)
	if err != nil {
		return sqlcgen.VideoFile{}, err
	}
	defer body.Close()
	// Same stable key, same invalidation as an upload: a frame-pick replaces the
	// poster's bytes at a URL nothing else changes (see replacePoster).
	return s.replacePoster(ctx, v, body, int64(len(jpg)), "image/jpeg", "frame.jpg")
}

// thumbnailKey is the deterministic storage key for a video's poster image.
// The layout lives in internal/media (media.VideoThumbnailKey) because the
// PeerTube importer has to recognise the same key shape to tell a native poster
// apart from one an older release of it wrote; a second spelling of the
// convention here is exactly how those two would drift apart.
func thumbnailKey(videoID uuid.UUID) string {
	return media.VideoThumbnailKey(videoID)
}

// GetMetadata returns a video's stored technical metadata. The bool is false
// when none has been recorded (e.g. published without a prober, or not yet
// processed); a lookup miss is reported as absent, not an error.
func (s *Service) GetMetadata(ctx context.Context, videoID uuid.UUID) (sqlcgen.VideoMetadatum, bool, error) {
	m, err := s.repo.GetVideoMetadata(ctx, videoID)
	if err != nil {
		return sqlcgen.VideoMetadatum{}, false, nil
	}
	return m, true, nil
}

// metadataParams maps probe Metadata to upsert params, leaving unknown (zero)
// measures NULL so the API can distinguish "not determined" from a real value.
func metadataParams(videoID uuid.UUID, md media.Metadata) sqlcgen.UpsertVideoMetadataParams {
	return sqlcgen.UpsertVideoMetadataParams{
		VideoID:         videoID,
		DurationSeconds: posInt32(md.DurationSeconds),
		Width:           posInt32(md.Width),
		Height:          posInt32(md.Height),
	}
}

// posInt32 returns a pointer to n as int32 when n is positive, else nil (NULL).
func posInt32(n int) *int32 {
	if n <= 0 {
		return nil
	}
	v := int32(n)
	return &v
}

// AcceptedVideoExt reports the normalized (lowercased) extension of filename
// when it is an accepted video container (base OR additional set), else
// ("", false). This is the permissive/full-universe form — the pre-W10
// allowlist — used where only container RECOGNITION matters (e.g. the import
// auto-resolver's routing); enforcement sites that honor the runtime
// upload_additional_extensions_enabled gate use AcceptedVideoExtGated.
func AcceptedVideoExt(filename string) (string, bool) {
	return AcceptedVideoExtGated(filename, true)
}

// AcceptedVideoExtGated is the gate-aware upload type check (config-parity
// W10): with additional=false only the base container set is accepted; with
// additional=true the full (pre-W10) universe is. Exposed so the HTTP layer
// validates a declared filename up front against the exact same allow-list
// AttachOriginal enforces.
func AcceptedVideoExtGated(filename string, additional bool) (string, bool) {
	ext := strings.ToLower(filepath.Ext(filename))
	if baseVideoExts[ext] || (additional && additionalVideoExts[ext]) {
		return ext, true
	}
	return "", false
}

// acceptedExt is the service-level upload type gate: the base set plus, while
// the wired additional-extensions gate allows it (nil = allowed, the pre-W10
// behavior), the additional set.
func (s *Service) acceptedExt(filename string) (string, bool) {
	return AcceptedVideoExtGated(filename, s.additionalExtsAllowed())
}

// additionalExtsAllowed resolves the runtime additional-extensions gate
// (upload_additional_extensions_enabled); nil = allowed.
func (s *Service) additionalExtsAllowed() bool {
	return s.additionalExtGate == nil || s.additionalExtGate()
}

// videoContentTypeExts maps common video-container MIME types to a canonical
// extension (always one the base/additional allow-list covers). Used as the fallback type
// gate for URL imports whose path carries no usable extension.
var videoContentTypeExts = map[string]string{
	"video/mp4":        ".mp4",
	"video/x-m4v":      ".m4v",
	"video/quicktime":  ".mov",
	"video/webm":       ".webm",
	"video/x-matroska": ".mkv",
	"video/x-msvideo":  ".avi",
	"video/ogg":        ".ogv",
	"application/ogg":  ".ogv",
	"video/mpeg":       ".mpeg",
	"video/mp2t":       ".ts",
	"video/x-flv":      ".flv",
	"video/x-ms-wmv":   ".wmv",
	"video/3gpp":       ".3gp",
	// Audio-only media types; each maps to an extension in baseVideoExts.
	"audio/mpeg":   ".mp3",
	"audio/mp3":    ".mp3",
	"audio/mp4":    ".m4a",
	"audio/x-m4a":  ".m4a",
	"audio/m4a":    ".m4a",
	"audio/x-m4b":  ".m4b",
	"audio/aac":    ".aac",
	"audio/flac":   ".flac",
	"audio/x-flac": ".flac",
	"audio/wav":    ".wav",
	"audio/x-wav":  ".wav",
	"audio/wave":   ".wav",
	"audio/ogg":    ".ogg",
	"audio/opus":   ".opus",
}

// AcceptedVideoContentType reports the canonical extension for a video-container
// media type (exact media type, no parameters), and false otherwise. It lets
// other packages (e.g. the import auto-resolver) reuse the SAME container
// allow-list the upload gate applies, without duplicating the map.
func AcceptedVideoContentType(mediaType string) (string, bool) {
	ext, ok := videoContentTypeExts[strings.ToLower(strings.TrimSpace(mediaType))]
	return ext, ok
}

// extForContentType returns a canonical extension for a video-container content
// type (media type only; any ";charset=…" parameters and case are ignored), and
// false when the type is not a recognised video container.
func extForContentType(contentType string) (string, bool) {
	mediaType := strings.ToLower(strings.TrimSpace(contentType))
	if i := strings.IndexByte(mediaType, ';'); i >= 0 {
		mediaType = strings.TrimSpace(mediaType[:i])
	}
	ext, ok := videoContentTypeExts[mediaType]
	return ext, ok
}

// originalKey builds the storage key for the video file served for web playback.
// PeerTube-aligned layout: it lives under web-videos/ (one top-level dir per asset
// kind — see .ralph/specs/storage-layout.md), named by video id. With no transcode
// pipeline yet this is the unmodified upload; when transcoding lands the archived
// source moves to original-video-files/ and renditions stay here.
func originalKey(videoID uuid.UUID, ext string) string {
	return "web-videos/" + videoID.String() + ext
}

// GetByID returns a video joined with its owning account's id (for the caller's
// privacy/authorization decision). Miss → ErrNotFound.
func (s *Service) GetByID(ctx context.Context, id uuid.UUID) (sqlcgen.GetVideoByIDRow, error) {
	v, err := s.repo.GetVideoByID(ctx, id)
	if err != nil {
		return sqlcgen.GetVideoByIDRow{}, videoLookupError(err)
	}
	return v, nil
}

// Only a completed lookup with no row establishes that the video is missing.
func videoLookupError(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// ShortCodeLen is the length of videos.short_code: 11 base58 characters, about
// 64.5 bits. Fixed, because the code carries no length information — it is
// opaque, unlike the 16-22 character sids in internal/shortid, which vary with
// the magnitude of the UUID they re-encode.
const ShortCodeLen = 11

// ValidShortCode reports whether s is shaped like a stored short code. It is the
// same contract migration 0126 enforces in the database with a CHECK.
//
// Callers must answer a bad shape with 404, never 400 — see pathUUID's rule. A
// distinguishable "malformed" reply would turn this into an enumeration oracle,
// and that matters more here than for a UUID: an unlisted video is protected by
// the obscurity of its URL alone, and a short code is a far smaller space to
// search than a v4 UUID.
func ValidShortCode(s string) bool {
	if len(s) != ShortCodeLen {
		return false
	}
	for _, r := range s {
		if !strings.ContainsRune(shortid.Alphabet, r) {
			return false
		}
	}
	return true
}

// IDByShortCode resolves a stored short code to the video it names. It returns
// only the id: the caller runs it through the same visibility check and detail
// assembly the by-uuid path uses, so the two ways of naming one video cannot
// drift apart on privacy semantics.
func (s *Service) IDByShortCode(ctx context.Context, code string) (uuid.UUID, error) {
	if !ValidShortCode(code) {
		return uuid.Nil, ErrNotFound
	}
	id, err := s.repo.GetVideoIDByShortCode(ctx, code)
	if err != nil {
		return uuid.Nil, videoLookupError(err)
	}
	return id, nil
}

// IDByLegacyUUID resolves a UUID that appeared in an older public URL — either
// one this instance minted itself (/videos/watch/{uuid}) or the source UUID of a
// video imported from PeerTube (/w/{shortUUID}, /videos/watch/{uuid}) — to the
// video it now names.
func (s *Service) IDByLegacyUUID(ctx context.Context, legacy uuid.UUID) (uuid.UUID, error) {
	if legacy == uuid.Nil {
		return uuid.Nil, ErrNotFound
	}
	id, err := s.repo.GetVideoIDByLegacyUUID(ctx, legacy)
	if err != nil {
		return uuid.Nil, videoLookupError(err)
	}
	return id, nil
}

// OriginalFileKey returns the storage key of a video's stored original file, or
// ErrNotFound when it has none (never uploaded / already GC'd). The auto-caption
// worker uses it to locate the source media it extracts audio from.
func (s *Service) OriginalFileKey(ctx context.Context, videoID uuid.UUID) (string, error) {
	f, err := s.repo.GetVideoFileByKind(ctx, sqlcgen.GetVideoFileByKindParams{VideoID: videoID, Kind: "original"})
	if err != nil {
		return "", ErrNotFound
	}
	return f.StorageKey, nil
}

// UpdateInput is a partial video update: nil fields are left unchanged. Privacy,
// when set, is already validated by the HTTP layer.
type UpdateInput struct {
	// FromChannelID records the source authorized by the HTTP layer.
	FromChannelID uuid.UUID

	// ChannelID: nil leaves the video where it is; a non-nil id MOVES it to that
	// channel (T20). The service does not authorize the target — the HTTP layer
	// has already proven the actor manages both channels.
	ChannelID   *uuid.UUID
	Title       *string
	Description *string
	Privacy     *string
	// Category, Language, License: nil leaves the field unchanged; a non-nil value
	// (validated by the HTTP layer) sets it. Clearing back to unset is not yet
	// supported (the COALESCE update cannot distinguish keep from clear).
	Category *string
	Language *string
	License  *string
	// Support: nil leaves the support text unchanged; a non-nil value sets it
	// ("" clears it). The HTTP layer caps its length (MaxSupportLen).
	Support *string
	// Tags: nil leaves the tag set unchanged; a non-nil slice replaces it in
	// full (an empty slice clears all tags).
	Tags *[]string
	// PublishAt: nil leaves the schedule unchanged; a non-nil (future — the
	// HTTP layer validates) time sets it. Only accepted while the video is not
	// yet published (ErrPublished otherwise).
	PublishAt *time.Time
	// OriginallyPublishedAt: when this video was FIRST published elsewhere
	// (migration 0119). nil leaves it unchanged; a non-nil value sets it. Unlike
	// PublishAt it is pure metadata — it schedules nothing and is accepted at any
	// state, including on a long-published video, because it describes the past.
	// Clearing it back to NULL is not supported, for the same reason the taxonomy
	// fields above cannot be cleared (the COALESCE update cannot tell keep from
	// clear).
	OriginallyPublishedAt *time.Time
	// IsSensitive: nil leaves the sensitive-content flag unchanged; a non-nil
	// value sets it.
	IsSensitive *bool
	// SensitiveFlags: nil leaves the flags unchanged; a non-nil slice replaces
	// them (empty clears). A non-empty set also marks the video sensitive.
	SensitiveFlags *[]string
	// SensitiveReason: nil leaves the content-warning text unchanged; a non-nil
	// value sets it (an empty string clears it). Trimmed here; the HTTP layer
	// caps its length.
	SensitiveReason *string
	// CommentsPolicy: nil leaves the per-video comment policy unchanged; a
	// non-nil value (validated by the HTTP layer) sets it (config-parity W9).
	CommentsPolicy *string
	// DownloadEnabled: nil leaves the per-video download policy unchanged; a
	// non-nil value sets it.
	DownloadEnabled *bool
	// PublishAfterTranscode: nil leaves the flag unchanged; a non-nil value sets
	// it. Setting it true on an already-published, not-yet-public video with a
	// live transcode job holds the video in 'transcoding' until that job finishes
	// (see UpdateForActor). It is otherwise a plain metadata write.
	PublishAfterTranscode *bool
}

// Update changes a video's mutable metadata. It preserves the owner-only
// service contract used by creator flows; a non-owner gets ErrForbidden and an
// unknown id gets ErrNotFound.
func (s *Service) Update(ctx context.Context, ownerID, id uuid.UUID, in UpdateInput) (sqlcgen.Video, error) {
	return s.UpdateForActor(ctx, ownerID, id, in, false)
}

// UpdateForActor changes a video's mutable metadata for its owner or, when
// canManage is true, a moderator/admin acting through the HTTP policy layer.
// actorID remains distinct from the video's owner so callers can preserve the
// real actor in audit/event context. Unknown ids still return ErrNotFound.
func (s *Service) UpdateForActor(ctx context.Context, actorID, id uuid.UUID, in UpdateInput, canManage bool) (sqlcgen.Video, error) {
	v, err := s.GetByID(ctx, id)
	if err != nil {
		return sqlcgen.Video{}, err
	}
	if v.OwnerID != actorID && !canManage {
		return sqlcgen.Video{}, ErrForbidden
	}
	if in.PublishAt != nil && v.State == "published" {
		// A publish time only makes sense before publication (§17).
		return sqlcgen.Video{}, ErrPublished
	}
	// A move stays inside ONE owner's channels. A video's owner is derived from
	// its channel, so a cross-owner move is a transfer, which this is not — and
	// no actor class (editor collaborator, staff) is exempt. Enforced here, not
	// only in the handler, so no caller can route around it. A same-owner move
	// also leaves storage quota where it was (the owner is unchanged), so no
	// quota re-check is needed.
	if in.ChannelID != nil && in.FromChannelID != uuid.Nil && in.FromChannelID != v.ChannelID {
		return sqlcgen.Video{}, ErrMoveRefused
	}
	moved := in.ChannelID != nil && *in.ChannelID != v.ChannelID
	if moved {
		target, terr := s.repo.GetChannelByID(ctx, *in.ChannelID)
		if terr != nil || target.OwnerID != v.OwnerID {
			return sqlcgen.Video{}, ErrMoveRefused
		}
	}
	// Switching to privacy=password requires the video to already hold >=1
	// password (CORE-17). Checked BEFORE the write so a rejected switch leaves the
	// privacy untouched.
	if in.Privacy != nil && *in.Privacy == PrivacyPassword {
		has, hErr := s.HasPassword(ctx, id)
		if hErr != nil {
			return sqlcgen.Video{}, hErr
		}
		if !has {
			return sqlcgen.Video{}, ErrPasswordRequired
		}
	}
	updated, err := s.repo.UpdateVideo(ctx, sqlcgen.UpdateVideoParams{
		ID:              id,
		Title:           pgconv.TrimPtr(in.Title),
		Description:     pgconv.TrimPtr(in.Description),
		Privacy:         in.Privacy,
		Category:        in.Category,
		Language:        in.Language,
		License:         in.License,
		PublishAt:       timestamptz(in.PublishAt),
		IsSensitive:     sensitiveWithFlags(in.IsSensitive, in.SensitiveFlags),
		SensitiveFlags:  sensitiveFlagsPatch(in.IsSensitive, in.SensitiveFlags),
		SensitiveReason: pgconv.TrimPtr(in.SensitiveReason),
		Support:         pgconv.TrimPtr(in.Support),
		CommentsPolicy:  in.CommentsPolicy,
		DownloadEnabled: in.DownloadEnabled,
		ChannelID:       pgconv.UUIDPtr(in.ChannelID),
		FromChannelID:   v.ChannelID,

		OriginallyPublishedAt: timestamptz(in.OriginallyPublishedAt),
		PublishAfterTranscode: in.PublishAfterTranscode,
	})
	if in.ChannelID != nil && errors.Is(err, pgx.ErrNoRows) {
		return sqlcgen.Video{}, ErrMoveRefused
	}
	if err != nil {
		return sqlcgen.Video{}, err
	}
	if in.Tags != nil {
		// Full replace: clear then insert the normalized set.
		if err := s.repo.DeleteVideoTags(ctx, id); err != nil {
			return sqlcgen.Video{}, err
		}
		if tags := NormalizeTags(*in.Tags); len(tags) > 0 {
			if err := s.repo.InsertVideoTags(ctx, sqlcgen.InsertVideoTagsParams{VideoID: id, Tags: tags}); err != nil {
				return sqlcgen.Video{}, err
			}
		}
	}
	// Publish-after-transcode toggle edge cases. v is the pre-update row, so its
	// State/Privacy are the values "at the start" of this update.
	//
	// ON: for a video that is ALREADY published but has never been publicly
	// visible (privacy was not 'public' at the start) with a live transcode job
	// AND transcoding actually running (a zombie pending job while the runtime
	// gate is off must not hold a video nothing will release), park it in
	// 'transcoding' until that job completes — so the toggle works even when a
	// fast upload published (auto-created private) before the user hit Publish.
	// A publicly-visible video is never yanked back to hidden, and a video with
	// no live job just stores the flag (state unchanged). enterTranscodeHold
	// re-checks the live job after the hold write: the last job may complete in
	// the window between the check and the write (its completion hook saw
	// 'published' and no-op'd), in which case the hold is released immediately
	// rather than stranding until the sweeper.
	//
	// OFF: for a currently HELD video, honor the intent and release the hold now
	// (the CAS publishes exactly once even against a racing completion hook).
	if in.PublishAfterTranscode != nil {
		switch {
		case *in.PublishAfterTranscode &&
			v.State == "published" && v.Privacy != "public" &&
			s.transcodeWillRun != nil && s.transcodeWillRun() &&
			s.hasLiveTranscodeJob != nil && s.hasLiveTranscodeJob(ctx, id):
			held, herr := s.enterTranscodeHold(ctx, id)
			if herr != nil {
				return sqlcgen.Video{}, herr
			}
			updated = held
		case !*in.PublishAfterTranscode && v.State == "transcoding":
			if rerr := s.ReleaseTranscodeHold(ctx, id); rerr != nil {
				return sqlcgen.Video{}, rerr
			}
			updated.State = "published"
		}
	}
	s.fireUpdateHooks(ctx, v, moved)
	return updated, nil
}

// fireUpdateHooks runs the side effects of an edit — the update hooks (search
// reindex, federation Update, IPFS sync) and, for a channel move, the move hooks
// (federation retract to the old channel's followers). v is the PRE-edit row:
// whether this video was public+published before the edit is the fact
// federation needs to tell a retraction from a video no peer ever held (see
// WithUpdateHook), and v.ChannelID is the channel a move left. Shared by the
// same-owner move above and the cross-owner one (AcceptOwnershipChange).
func (s *Service) fireUpdateHooks(ctx context.Context, v sqlcgen.GetVideoByIDRow, moved bool) {
	wasFederated := v.Privacy == "public" && v.State == "published"
	for _, hook := range s.onUpdate {
		hook(ctx, v.ID, wasFederated)
	}
	if moved {
		for _, hook := range s.onMove {
			hook(ctx, v.ID, v.ChannelID, wasFederated)
		}
	}
}

// PrefillMetadata fills a video's title/description from an importer's metadata
// probe (e.g. yt-dlp), but ONLY where the current value is empty — it never
// overwrites text the creator already entered. Blank inputs are ignored. Unknown
// id → ErrNotFound. It does NOT re-check ownership: the caller (the URL-import
// worker) has already authorised the video via AttachOriginal, and this only
// touches the same draft's own metadata.
func (s *Service) PrefillMetadata(ctx context.Context, videoID uuid.UUID, title, description string) error {
	v, err := s.GetByID(ctx, videoID)
	if err != nil {
		return err
	}
	var titlePtr, descPtr *string
	if strings.TrimSpace(v.Title) == "" {
		if t := strings.TrimSpace(title); t != "" {
			titlePtr = &t
		}
	}
	if strings.TrimSpace(v.Description) == "" {
		if d := strings.TrimSpace(description); d != "" {
			descPtr = &d
		}
	}
	if titlePtr == nil && descPtr == nil {
		return nil // nothing to fill — the creator already set both
	}
	_, err = s.repo.UpdateVideo(ctx, sqlcgen.UpdateVideoParams{
		ID:          videoID,
		Title:       titlePtr,
		Description: descPtr,
	})
	return err
}

// Delete removes a video under the owner-only service contract.
func (s *Service) Delete(ctx context.Context, ownerID, id uuid.UUID) error {
	return s.DeleteForActor(ctx, ownerID, id, false)
}

// DeleteForActor removes a video for its owner or, when canManage is true, a
// moderator/admin acting through the HTTP policy layer. actorID is used only
// for authorization; the handler retains it as the audit actor.
func (s *Service) DeleteForActor(ctx context.Context, actorID, id uuid.UUID, canManage bool) error {
	v, err := s.GetByID(ctx, id)
	if err != nil {
		return err
	}
	if v.OwnerID != actorID && !canManage {
		return ErrForbidden
	}
	if err := s.repo.DeleteVideo(ctx, id); err != nil {
		return err
	}
	for _, hook := range s.onDelete {
		hook(ctx, id, v.ChannelID, v.Privacy == "public")
	}
	return nil
}

// VideoIDsByChannel returns every video id in a channel, UNPAGINATED — for the
// sweeps that must visit all of them (the channel-deletion edge purge, exactly
// like the account-deletion blob sweep this query was written for). Deliberately
// id-only: the callers re-derive per-video state themselves, and hydrating
// discovery-card rows for a sweep would be N pointless JOINs.
func (s *Service) VideoIDsByChannel(ctx context.Context, channelID uuid.UUID) ([]uuid.UUID, error) {
	return s.repo.ListVideoIDsByChannel(ctx, channelID)
}

// ListByChannel returns one page of a channel's videos (the owner's view) with
// discovery-card data, plus the channel's total. sort is "published_at" (oldest
// first) or anything else for newest first — the previous fixed behaviour and
// the default. This used to return EVERY video in the channel; the caller clamps
// limit/offset.
func (s *Service) ListByChannel(ctx context.Context, channelID uuid.UUID, sort string, limit, offset int32) ([]FeedItem, int64, error) {
	rows, err := s.repo.ListVideosByChannel(ctx, sqlcgen.ListVideosByChannelParams{
		ChannelID:    channelID,
		Sort:         NormalizeChannelSort(sort),
		ResultLimit:  limit,
		ResultOffset: offset,
	})
	if err != nil {
		return nil, 0, err
	}
	total, err := s.repo.CountVideosByChannel(ctx, channelID)
	if err != nil {
		return nil, 0, err
	}
	items := make([]FeedItem, 0, len(rows))
	for _, r := range rows {
		it := newFeedItem(r.ID, r.ChannelID, r.Title, r.Description, r.Privacy, r.State, r.CreatedAt, r.UpdatedAt, r.Views, r.HasThumbnail, r.ChannelHandle, r.ChannelDisplayName, r.DurationSeconds, r.IsSensitive, r.SensitiveFlags, r.SensitiveReason, r.ShortCode, r.ListedAt)
		it.AuthorDisplayName = r.AuthorDisplayName
		it.PublishAt = TimePtr(r.PublishAt) // studio view: badge scheduled videos
		it.Blocked = r.Blocked              // studio view: badge blocked videos
		it.BlockReason = r.BlockReason      // ...and why (A16 ruling)
		items = append(items, it)
	}
	return items, total, nil
}

// OwnerListFilter narrows ListByOwner. A zero field is "no filter".
type OwnerListFilter struct {
	Query     string     // case-insensitive title substring (LIKE wildcards are literal)
	Privacy   string     // exact privacy value
	State     string     // exact lifecycle state
	ChannelID *uuid.UUID // one of the owner's channels; a foreign id matches nothing
}

// likeEscaper makes %, _ and \ literal inside an ILIKE pattern.
var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// ListByOwner returns one page of EVERY video across the channels ownerID owns
// (the studio "My videos" view: any state, drafts and private included) plus the
// filtered total. Ownership is part of the query's WHERE, so a channel_id that
// is not the caller's matches nothing instead of leaking another account's
// rows. sort follows ListByChannel.
func (s *Service) ListByOwner(ctx context.Context, ownerID uuid.UUID, f OwnerListFilter, sort string, limit, offset int32) ([]FeedItem, int64, error) {
	var q, privacy, state *string
	if t := strings.TrimSpace(f.Query); t != "" {
		e := likeEscaper.Replace(t)
		q = &e
	}
	if f.Privacy != "" {
		privacy = &f.Privacy
	}
	if f.State != "" {
		state = &f.State
	}
	var chID pgtype.UUID
	if f.ChannelID != nil {
		chID = pgtype.UUID{Bytes: *f.ChannelID, Valid: true}
	}
	rows, err := s.repo.ListOwnerVideos(ctx, sqlcgen.ListOwnerVideosParams{
		OwnerID: ownerID, Q: q, Privacy: privacy, State: state, ChannelID: chID,
		Sort: NormalizeChannelSort(sort), ResultLimit: limit, ResultOffset: offset,
	})
	if err != nil {
		return nil, 0, err
	}
	total, err := s.repo.CountOwnerVideos(ctx, sqlcgen.CountOwnerVideosParams{
		OwnerID: ownerID, Q: q, Privacy: privacy, State: state, ChannelID: chID,
	})
	if err != nil {
		return nil, 0, err
	}
	items := make([]FeedItem, 0, len(rows))
	for _, r := range rows {
		it := newFeedItem(r.ID, r.ChannelID, r.Title, r.Description, r.Privacy, r.State, r.CreatedAt, r.UpdatedAt, r.Views, r.HasThumbnail, r.ChannelHandle, r.ChannelDisplayName, r.DurationSeconds, r.IsSensitive, r.SensitiveFlags, r.SensitiveReason, r.ShortCode, r.ListedAt)
		it.AuthorDisplayName = r.AuthorDisplayName
		it.PublishAt = TimePtr(r.PublishAt)
		it.Blocked = r.Blocked
		it.BlockReason = r.BlockReason
		items = append(items, it)
	}
	return items, total, nil
}

// ListPublicByChannel returns one page of a channel's public, published videos
// (the public view) with discovery-card data, plus the matching total. When
// hideSensitive is true, sensitive videos are excluded for the instance-level
// "hide" policy — that exclusion is now applied IN THE QUERY rather than by
// skipping rows here, because a Go-side skip under a LIMIT would hand back short
// pages and a total counting rows the viewer can never see. sort is
// "published_at" (oldest first) or anything else for newest first.
//
// viewerID/viewerAuthed carry WHO is asking, because this list is per-viewer
// like every other public list: an owner the viewer has muted or blocked drops
// out of it (A16 ruling). An anonymous caller passes a NULL viewer, which makes
// both clauses trivially true.
func (s *Service) ListPublicByChannel(ctx context.Context, channelID uuid.UUID, viewerID uuid.UUID, viewerAuthed bool, hideSensitive bool, sort string, limit, offset int32) ([]FeedItem, int64, error) {
	viewer := pgtype.UUID{Bytes: viewerID, Valid: viewerAuthed}
	rows, err := s.repo.ListPublicVideosByChannel(ctx, sqlcgen.ListPublicVideosByChannelParams{
		ChannelID:     channelID,
		ViewerID:      viewer,
		HideSensitive: hideSensitive,
		Sort:          NormalizeChannelSort(sort),
		ResultLimit:   limit,
		ResultOffset:  offset,
	})
	if err != nil {
		return nil, 0, err
	}
	total, err := s.repo.CountPublicVideosByChannelVisible(ctx, sqlcgen.CountPublicVideosByChannelVisibleParams{
		ChannelID: channelID, ViewerID: viewer, HideSensitive: hideSensitive,
	})
	if err != nil {
		return nil, 0, err
	}
	items := make([]FeedItem, 0, len(rows))
	for _, r := range rows {
		it := newFeedItem(r.ID, r.ChannelID, r.Title, r.Description, r.Privacy, r.State, r.CreatedAt, r.UpdatedAt, r.Views, r.HasThumbnail, r.ChannelHandle, r.ChannelDisplayName, r.DurationSeconds, r.IsSensitive, r.SensitiveFlags, r.SensitiveReason, r.ShortCode, r.ListedAt)
		it.AuthorDisplayName = r.AuthorDisplayName
		items = append(items, it)
	}
	return items, total, nil
}

// ListPublicByOwner lists an account's public, published videos across all of
// its channels (the profile Videos tab) with the same visibility filters as
// ListPublicByChannel: no private/unlisted/blocked/quarantined/unpublished
// video, the per-viewer mute/block clause, and sensitive-content hiding.
func (s *Service) ListPublicByOwner(ctx context.Context, ownerID uuid.UUID, viewerID uuid.UUID, viewerAuthed bool, hideSensitive bool, sort string, limit, offset int32) ([]FeedItem, int64, error) {
	viewer := pgtype.UUID{Bytes: viewerID, Valid: viewerAuthed}
	rows, err := s.repo.ListPublicVideosByOwner(ctx, sqlcgen.ListPublicVideosByOwnerParams{
		OwnerID:       ownerID,
		ViewerID:      viewer,
		HideSensitive: hideSensitive,
		Sort:          NormalizeChannelSort(sort),
		ResultLimit:   limit,
		ResultOffset:  offset,
	})
	if err != nil {
		return nil, 0, err
	}
	total, err := s.repo.CountPublicVideosByOwnerVisible(ctx, sqlcgen.CountPublicVideosByOwnerVisibleParams{
		OwnerID: ownerID, ViewerID: viewer, HideSensitive: hideSensitive,
	})
	if err != nil {
		return nil, 0, err
	}
	items := make([]FeedItem, 0, len(rows))
	for _, r := range rows {
		it := newFeedItem(r.ID, r.ChannelID, r.Title, r.Description, r.Privacy, r.State, r.CreatedAt, r.UpdatedAt, r.Views, r.HasThumbnail, r.ChannelHandle, r.ChannelDisplayName, r.DurationSeconds, r.IsSensitive, r.SensitiveFlags, r.SensitiveReason, r.ShortCode, r.ListedAt)
		it.AuthorDisplayName = r.AuthorDisplayName
		items = append(items, it)
	}
	return items, total, nil
}

// FeedItem is a video plus discovery-card data: its view count, whether a
// poster image is available, and the probed duration (nil when unknown) so a
// card can show a length badge / resume progress bar. PublishAt is populated
// only on the owner (studio) channel list, where scheduled videos are visible.
//
// A FeedItem may also be a REMOTE video card (remote-content §3-4): Remote is
// true, Domain names the origin instance, WatchURL/StreamURL point at the
// origin (Vidra never mirrors remote media; the cached poster is served at
// GET /remote-videos/{id}/thumbnail), ChannelHandle carries the remote
// channel's name@domain identity, and Video.ChannelID/Privacy/State are zero
// values (a remote video has no local channel or lifecycle).
type FeedItem struct {
	Video              sqlcgen.Video
	Tags               []string // Canonical metadata for ranked-id authorization.
	Views              int64
	HasThumbnail       bool
	ChannelHandle      string
	ChannelDisplayName string
	// AuthorDisplayName is the uploader ACCOUNT's display name (config-parity
	// W5/W9: miniature_prefer_author_display_name), carried alongside the
	// channel identity on local cards; empty on remote cards (no local
	// account).
	AuthorDisplayName string
	DurationSeconds   *int32
	PublishAt         *time.Time
	// Blocked is set only on the OWNER/editor channel-management listing: a
	// moderator block changes neither state nor privacy, so without it the
	// owner's dashboard shows a taken-down video as "published". Public feeds
	// never return a blocked row, so it is false everywhere else.
	Blocked bool
	// BlockReason is the moderator's reason for that block, set on the same
	// owner-only listing and empty when the video is not blocked. It travels
	// with Blocked so a badge and its explanation cannot come from different
	// reads (the A16 ruling: the creator sees WHY).
	BlockReason string

	Remote    bool
	Domain    string
	WatchURL  string
	StreamURL *string
}

// newFeedItem packages a video's columns and card data into a FeedItem. It lets
// the (structurally identical but distinct) sqlc row types from the feed,
// search, and channel-list queries share one conversion.
func newFeedItem(id, channelID uuid.UUID, title, description, privacy, state string, createdAt, updatedAt time.Time, views int64, hasThumbnail bool, channelHandle, channelDisplayName string, durationSeconds *int32, isSensitive bool, sensitiveFlags []string, sensitiveReason, shortCode string, listedAt time.Time) FeedItem {
	// A card only needs an additional timestamp when its catalogue date
	// differs from its creation date. Details can also report an equal source timestamp.
	var sourcePublishedAt pgtype.Timestamptz
	if !listedAt.IsZero() && !listedAt.Equal(createdAt) {
		sourcePublishedAt = pgtype.Timestamptz{Time: listedAt, Valid: true}
	}
	return FeedItem{
		Video: sqlcgen.Video{
			ID: id, ChannelID: channelID, Title: title, Description: description,
			Privacy: privacy, State: state, CreatedAt: createdAt, UpdatedAt: updatedAt, PeertubePublishedAt: sourcePublishedAt,
			IsSensitive: isSensitive, SensitiveFlags: sensitiveFlags, SensitiveReason: sensitiveReason,
			// Empty on a REMOTE card: the UNION's remote branch selects
			// ''::text, because a federated video has no local short code.
			ShortCode: shortCode,
		},
		Views:              views,
		HasThumbnail:       hasThumbnail,
		ChannelHandle:      channelHandle,
		ChannelDisplayName: channelDisplayName,
		DurationSeconds:    durationSeconds,
	}
}

// remoteCard stamps the remote-card fields (remote-content §3-4) onto a
// FeedItem built from one of the UNION feed queries. Local rows carry empty
// remote fields, so this is a no-op for them.
func remoteCard(it FeedItem, remote bool, domain, watchURL string, streamURL *string) FeedItem {
	it.Remote = remote
	it.Domain = domain
	it.WatchURL = watchURL
	it.StreamURL = streamURL
	return it
}

// feedSorts are the accepted feed ordering modes.
//
// "hot" is deliberately absent: a windowed engagement score needs per-window
// view/like counters (only all-time totals exist), and "trending" already is
// the age-decayed engagement sort — a second name for it would be dishonest.
var feedSorts = map[string]bool{
	"recent": true, "popular": true, "trending": true,
	"originally_published_at": true, "name": true,
}

// NormalizeFeedSort returns sort when it is a recognised mode, else "recent".
func NormalizeFeedSort(sort string) string {
	if feedSorts[sort] {
		return sort
	}
	return "recent"
}

// FeedScopeAll is the feed ?scope value that adds federated remote videos to
// the public feed (remote-content §4); the default scope is local-only.
const FeedScopeAll = "all"

// NormalizeFeedScope returns "all" when asked for it, else "local" (the
// default; unknown values fall back like NormalizeFeedSort).
func NormalizeFeedScope(scope string) string {
	if scope == FeedScopeAll {
		return FeedScopeAll
	}
	return "local"
}

// FeedFilter narrows the public feed. Zero values mean "no filter". Tag is
// matched exactly against the stored (lowercased) tag set; Category and
// Language are taxonomy ids the HTTP layer has already validated.
type FeedFilter struct {
	Tag      string
	Category string
	Language string
	// Languages (browse feed only; search uses the single Language) are
	// language taxonomy ids: a video matches when its language is ANY of them.
	// Empty = no filter.
	Languages []string
	// License is a taxonomy id honoured by the SEARCH path only — the feed
	// queries have no predicate for it, so it is ignored by ListPublic.
	License string
	// HideSensitive excludes is_sensitive videos (the server-side enforcement of
	// the "hide" sensitive-content policy on the public browse/search surfaces).
	HideSensitive bool
}

// ListPublic returns the cross-channel public feed in the requested order
// (recent|popular|trending|originally_published_at|name; unknown → recent), optionally narrowed by filter,
// each item carrying its view count and poster availability. scope=all
// (remote-content §4) adds federated remote videos (excluded whenever a
// tag/category/language filter is active — remote videos carry no local
// taxonomy); the default local scope never includes them. The caller clamps
// limit/offset.
func (s *Service) ListPublic(ctx context.Context, sort, scope string, filter FeedFilter, viewerID uuid.UUID, viewerAuthed bool, limit, offset int32) ([]FeedItem, Total, error) {
	if !viewerAuthed && s.anon != nil {
		return s.listPublicAnonymous(ctx, sort, scope, filter, limit, offset)
	}
	return s.listPublic(ctx, sort, scope, filter, viewerID, viewerAuthed, limit, offset)
}

func (s *Service) listPublic(ctx context.Context, sort, scope string, filter FeedFilter, viewerID uuid.UUID, viewerAuthed bool, limit, offset int32) ([]FeedItem, Total, error) {
	viewer := pgtype.UUID{Bytes: viewerID, Valid: viewerAuthed}
	includeRemote := NormalizeFeedScope(scope) == FeedScopeAll
	tag, category, language := nilIfEmpty(strings.ToLower(filter.Tag)), nilIfEmpty(filter.Category), filter.Languages
	if len(language) == 0 {
		language = nil // NULL = no filter; an empty array would match nothing
	}
	sort = NormalizeFeedSort(sort)
	var (
		rows  []sqlcgen.ListPublicVideosSortedRow
		total Total
		err   error
	)
	plain := !includeRemote && tag == nil && category == nil && language == nil
	switch {
	case plain && !viewerAuthed:
		rows, total, err = s.listPublicLocalAnonymous(ctx, sort, filter.HideSensitive, limit, offset)
	case plain:
		rows, total, err = s.listPublicLocalViewer(ctx, sort, viewerID, filter.HideSensitive, limit, offset)
	default:
		rows, err = s.repo.ListPublicVideosSorted(ctx, sqlcgen.ListPublicVideosSortedParams{
			Sort:          sort,
			IncludeRemote: includeRemote,
			ViewerID:      viewer,
			Tag:           tag,
			Category:      category,
			Language:      language,
			HideSensitive: filter.HideSensitive,
			ResultLimit:   limit,
			ResultOffset:  offset,
		})
		if err == nil {
			// Same filters, same viewer, same scope — only the ordering and
			// the page bounds are dropped.
			var n int64
			stop := countStop(limit, offset)
			n, err = s.repo.CountPublicVideosSorted(ctx, sqlcgen.CountPublicVideosSortedParams{
				IncludeRemote: includeRemote,
				ViewerID:      viewer,
				Tag:           tag,
				Category:      category,
				Language:      language,
				HideSensitive: filter.HideSensitive,
				StopAfter:     stop,
			})
			total = totalFrom(n, stop)
		}
	}
	if err != nil {
		return nil, Total{}, err
	}
	items := make([]FeedItem, 0, len(rows))
	for _, r := range rows {
		it := newFeedItem(r.ID, r.ChannelID, r.Title, r.Description, r.Privacy, r.State, r.CreatedAt, r.UpdatedAt, r.Views, r.HasThumbnail, r.ChannelHandle, r.ChannelDisplayName, r.DurationSeconds, r.IsSensitive, r.SensitiveFlags, r.SensitiveReason, r.ShortCode, r.ListedAt)
		it.AuthorDisplayName = r.AuthorDisplayName
		items = append(items, remoteCard(it, r.Remote, r.Domain, r.WatchUrl, r.StreamUrl))
	}
	return items, total, nil
}

// listPublicLocalAnonymous serves the feed shape most page loads ask for (no
// viewer, local scope, no filter) from the statements written for it. They
// return ListPublicVideosSorted's columns, rows and order without building
// every public row to keep twenty.
func (s *Service) listPublicLocalAnonymous(ctx context.Context, sort string, hideSensitive bool, limit, offset int32) ([]sqlcgen.ListPublicVideosSortedRow, Total, error) {
	var rows []sqlcgen.ListPublicVideosSortedRow
	if sort == "recent" {
		page, err := s.repo.ListPublicVideosRecent(ctx, sqlcgen.ListPublicVideosRecentParams{
			HideSensitive: hideSensitive, ResultLimit: limit, ResultOffset: offset,
		})
		if err != nil {
			return nil, Total{}, err
		}
		rows = make([]sqlcgen.ListPublicVideosSortedRow, len(page))
		for i, r := range page {
			rows[i] = sqlcgen.ListPublicVideosSortedRow(r)
		}
	} else if page, ok, err := s.listFeedSnapshot(ctx, sort, pgtype.UUID{}, hideSensitive, limit, offset); err != nil {
		return nil, Total{}, err
	} else if ok {
		rows = page
	} else {
		page, err := s.repo.ListPublicVideosRanked(ctx, sqlcgen.ListPublicVideosRankedParams{
			Sort: sort, HideSensitive: hideSensitive, ResultLimit: limit, ResultOffset: offset,
		})
		if err != nil {
			return nil, Total{}, err
		}
		rows = make([]sqlcgen.ListPublicVideosSortedRow, len(page))
		for i, r := range page {
			rows[i] = sqlcgen.ListPublicVideosSortedRow(r)
		}
	}
	stop := countStop(limit, offset)
	n, err := s.repo.CountPublicVideosLocal(ctx, sqlcgen.CountPublicVideosLocalParams{
		HideSensitive: hideSensitive, StopAfter: stop,
	})
	return rows, totalFrom(n, stop), err
}

// listPublicLocalViewer is listPublicLocalAnonymous for a signed-in viewer: the
// same shape (local scope, no filter) with the viewer's internal videos, mutes,
// blocks and per-flag sensitive policy applied by statements written for it.
func (s *Service) listPublicLocalViewer(ctx context.Context, sort string, viewerID uuid.UUID, hideSensitive bool, limit, offset int32) ([]sqlcgen.ListPublicVideosSortedRow, Total, error) {
	var rows []sqlcgen.ListPublicVideosSortedRow
	if sort == "recent" {
		page, err := s.repo.ListPublicVideosRecentViewer(ctx, sqlcgen.ListPublicVideosRecentViewerParams{
			ViewerID: viewerID, HideSensitive: hideSensitive, ResultLimit: limit, ResultOffset: offset,
		})
		if err != nil {
			return nil, Total{}, err
		}
		rows = make([]sqlcgen.ListPublicVideosSortedRow, len(page))
		for i, r := range page {
			rows[i] = sqlcgen.ListPublicVideosSortedRow(r)
		}
	} else if page, ok, err := s.listFeedSnapshot(ctx, sort, pgtype.UUID{Bytes: viewerID, Valid: true}, hideSensitive, limit, offset); err != nil {
		return nil, Total{}, err
	} else if ok {
		rows = page
	} else {
		page, err := s.repo.ListPublicVideosRankedViewer(ctx, sqlcgen.ListPublicVideosRankedViewerParams{
			Sort: sort, ViewerID: viewerID, HideSensitive: hideSensitive, ResultLimit: limit, ResultOffset: offset,
		})
		if err != nil {
			return nil, Total{}, err
		}
		rows = make([]sqlcgen.ListPublicVideosSortedRow, len(page))
		for i, r := range page {
			rows[i] = sqlcgen.ListPublicVideosSortedRow(r)
		}
	}
	stop := countStop(limit, offset)
	n, err := s.repo.CountPublicVideosViewer(ctx, sqlcgen.CountPublicVideosViewerParams{
		ViewerID: viewerID, HideSensitive: hideSensitive, StopAfter: stop,
	})
	return rows, totalFrom(n, stop), err
}

// ListSubscriptions returns the user's subscriptions feed (remote-content §3):
// public, published videos from the LOCAL channels they follow UNIONed with the
// ingested remote videos of their ACCEPTED remote-channel follows, newest
// first, each carrying discovery-card data, with the matching total. The caller
// clamps limit/offset.
func (s *Service) ListSubscriptions(ctx context.Context, userID uuid.UUID, limit, offset int32) ([]FeedItem, int64, error) {
	return s.listSubscriptions(ctx, userID, limit, offset, true)
}

// ListLocalSubscriptions is ListSubscriptions without the remote branch of the
// UNION, filtered IN SQL so the LIMIT counts only rows the caller will keep (the
// token-gated RSS feed cannot render remote cards, and filtering after the
// LIMIT let a busy remote follow crowd local videos out of the window).
func (s *Service) ListLocalSubscriptions(ctx context.Context, userID uuid.UUID, limit int32) ([]FeedItem, error) {
	items, _, err := s.listSubscriptions(ctx, userID, limit, 0, false)
	return items, err
}

func (s *Service) listSubscriptions(ctx context.Context, userID uuid.UUID, limit, offset int32, includeRemote bool) ([]FeedItem, int64, error) {
	rows, err := s.repo.ListSubscriptionVideos(ctx, sqlcgen.ListSubscriptionVideosParams{
		LocalOnly:    !includeRemote,
		FollowerID:   userID,
		ResultLimit:  limit,
		ResultOffset: offset,
	})
	if err != nil {
		return nil, 0, err
	}
	var total int64
	if includeRemote { // the total is only read by the paginated API
		if total, err = s.repo.CountSubscriptionVideos(ctx, userID); err != nil {
			return nil, 0, err
		}
	}
	items := make([]FeedItem, 0, len(rows))
	for _, r := range rows {
		it := newFeedItem(r.ID, r.ChannelID, r.Title, r.Description, r.Privacy, r.State, r.CreatedAt, r.UpdatedAt, r.Views, r.HasThumbnail, r.ChannelHandle, r.ChannelDisplayName, r.DurationSeconds, r.IsSensitive, r.SensitiveFlags, r.SensitiveReason, r.ShortCode, r.ListedAt)
		it.AuthorDisplayName = r.AuthorDisplayName
		items = append(items, remoteCard(it, r.Remote, r.Domain, r.WatchUrl, r.StreamUrl))
	}
	return items, total, nil
}

// DownloadEnabledSet reports, in one query, which of ids have the per-video
// download flag on.
func (s *Service) DownloadEnabledSet(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]bool, error) {
	out := make(map[uuid.UUID]bool, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	on, err := s.repo.ListDownloadEnabledVideoIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, id := range on {
		out[id] = true
	}
	return out, nil
}

// Save adds videoID to userID's library (idempotent). The caller confirms the
// video is saveable (exists + public + published) first.
func (s *Service) Save(ctx context.Context, videoID, userID uuid.UUID) error {
	return s.repo.SaveVideo(ctx, sqlcgen.SaveVideoParams{UserID: userID, VideoID: videoID})
}

// Unsave removes videoID from userID's library (idempotent).
func (s *Service) Unsave(ctx context.Context, videoID, userID uuid.UUID) error {
	return s.repo.UnsaveVideo(ctx, sqlcgen.UnsaveVideoParams{UserID: userID, VideoID: videoID})
}

// ListSaved returns userID's saved public, published videos as feed cards,
// newest-saved first, with the matching total. The caller clamps limit/offset.
func (s *Service) ListSaved(ctx context.Context, userID uuid.UUID, limit, offset int32) ([]FeedItem, int64, error) {
	rows, err := s.repo.ListSavedVideos(ctx, sqlcgen.ListSavedVideosParams{
		UserID:       userID,
		ResultLimit:  limit,
		ResultOffset: offset,
	})
	if err != nil {
		return nil, 0, err
	}
	total, err := s.repo.CountSavedVideos(ctx, userID)
	if err != nil {
		return nil, 0, err
	}
	items := make([]FeedItem, 0, len(rows))
	for _, r := range rows {
		it := newFeedItem(r.ID, r.ChannelID, r.Title, r.Description, r.Privacy, r.State, r.CreatedAt, r.UpdatedAt, r.Views, r.HasThumbnail, r.ChannelHandle, r.ChannelDisplayName, r.DurationSeconds, r.IsSensitive, r.SensitiveFlags, r.SensitiveReason, r.ShortCode, r.ListedAt)
		it.AuthorDisplayName = r.AuthorDisplayName
		items = append(items, it)
	}
	return items, total, nil
}

// HistoryItem is a watched video as a discovery card plus the viewer's saved
// resume position (seconds) and when they last watched it.
type HistoryItem struct {
	FeedItem
	PositionSeconds int32
	WatchedAt       time.Time
}

// RecordProgress upserts the caller's resume position (seconds, clamped to >= 0)
// for a video and moves it to the top of their watch history. The caller
// confirms the video is watchable (exists + public + published) first.
func (s *Service) RecordProgress(ctx context.Context, videoID, userID uuid.UUID, position int32) error {
	if position < 0 {
		position = 0
	}
	_, err := s.repo.UpsertWatchProgress(ctx, sqlcgen.UpsertWatchProgressParams{
		UserID:          userID,
		VideoID:         videoID,
		PositionSeconds: position,
	})
	return err
}

// Progress returns the caller's saved resume position for a video. The bool is
// false when no progress has been recorded (a miss is reported as absent — and a
// position of 0 — not an error).
func (s *Service) Progress(ctx context.Context, videoID, userID uuid.UUID) (int32, bool, error) {
	row, err := s.repo.GetWatchProgress(ctx, sqlcgen.GetWatchProgressParams{UserID: userID, VideoID: videoID})
	if err != nil {
		return 0, false, nil
	}
	return row.PositionSeconds, true, nil
}

// ListHistory returns the user's watch history (public, published videos),
// most-recently-watched first, as cards carrying the resume position and the
// time last watched. The caller clamps limit/offset. When inProgress is true it
// returns the "Continue watching" subset: entries with position >= 5s that are
// not effectively finished (>= 95% of the known duration), excluding
// barely-started and completed videos.
func (s *Service) ListHistory(ctx context.Context, userID uuid.UUID, limit, offset int32, inProgress bool) ([]HistoryItem, int64, error) {
	if inProgress {
		rows, err := s.repo.ListWatchHistoryInProgress(ctx, sqlcgen.ListWatchHistoryInProgressParams{
			UserID:       userID,
			ResultLimit:  limit,
			ResultOffset: offset,
		})
		if err != nil {
			return nil, 0, err
		}
		// Counted over the same in-progress window, not the whole history.
		total, err := s.repo.CountWatchHistoryInProgress(ctx, userID)
		if err != nil {
			return nil, 0, err
		}
		items := make([]HistoryItem, 0, len(rows))
		for _, r := range rows {
			it := newFeedItem(r.ID, r.ChannelID, r.Title, r.Description, r.Privacy, r.State, r.CreatedAt, r.UpdatedAt, r.Views, r.HasThumbnail, r.ChannelHandle, r.ChannelDisplayName, r.DurationSeconds, r.IsSensitive, r.SensitiveFlags, r.SensitiveReason, r.ShortCode, r.ListedAt)
			it.AuthorDisplayName = r.AuthorDisplayName
			items = append(items, HistoryItem{
				FeedItem:        it,
				PositionSeconds: r.PositionSeconds,
				WatchedAt:       r.WatchedAt,
			})
		}
		return items, total, nil
	}
	rows, err := s.repo.ListWatchHistory(ctx, sqlcgen.ListWatchHistoryParams{
		UserID:       userID,
		ResultLimit:  limit,
		ResultOffset: offset,
	})
	if err != nil {
		return nil, 0, err
	}
	total, err := s.repo.CountWatchHistory(ctx, userID)
	if err != nil {
		return nil, 0, err
	}
	items := make([]HistoryItem, 0, len(rows))
	for _, r := range rows {
		it := newFeedItem(r.ID, r.ChannelID, r.Title, r.Description, r.Privacy, r.State, r.CreatedAt, r.UpdatedAt, r.Views, r.HasThumbnail, r.ChannelHandle, r.ChannelDisplayName, r.DurationSeconds, r.IsSensitive, r.SensitiveFlags, r.SensitiveReason, r.ShortCode, r.ListedAt)
		it.AuthorDisplayName = r.AuthorDisplayName
		items = append(items, HistoryItem{
			FeedItem:        it,
			PositionSeconds: r.PositionSeconds,
			WatchedAt:       r.WatchedAt,
		})
	}
	return items, total, nil
}

// RemoveHistoryEntry removes a single video from the user's history (idempotent).
func (s *Service) RemoveHistoryEntry(ctx context.Context, videoID, userID uuid.UUID) error {
	return s.repo.DeleteWatchHistoryEntry(ctx, sqlcgen.DeleteWatchHistoryEntryParams{UserID: userID, VideoID: videoID})
}

// ClearHistory removes all of the user's watch history (idempotent).
func (s *Service) ClearHistory(ctx context.Context, userID uuid.UUID) error {
	return s.repo.ClearWatchHistory(ctx, userID)
}

// Accepted ?sort values for the public video search. SearchSortRelevance is the
// default and reproduces the endpoint's behaviour from before it took a sort at
// all: trigram similarity, then recency. The other four use the same
// `-field`/`field` convention. Publication sorts use the source timestamp
// for imports when available.
const (
	SearchSortRelevance   = "relevance"
	SearchSortNewest      = "-published_at"
	SearchSortOldest      = "published_at"
	SearchSortMostViewed  = "-views"
	SearchSortLeastViewed = "views"
	SearchSortDefault     = SearchSortRelevance
)

// searchSorts is the closed set the SearchPublicVideos ORDER BY has a CASE
// branch for. As with adminSorts, anything outside it must be REJECTED by the
// HTTP layer rather than passed through: an unrecognised value matches no
// branch and silently degrades to created_at-DESC, which looks like a working
// sort and is not one.
var searchSorts = []string{
	SearchSortRelevance,
	SearchSortNewest, SearchSortOldest,
	SearchSortMostViewed, SearchSortLeastViewed,
}

// SearchSorts returns the accepted ?sort values for the public video search.
func SearchSorts() []string { return append([]string(nil), searchSorts...) }

// SearchFilter is FeedFilter plus the narrowing filters that exist only on the
// search endpoint. Every added field is optional and its zero value is "no
// filter".
//
// It is a separate type rather than more fields on FeedFilter on purpose: the
// feed queries have no CASE branch or predicate for any of these, so a field
// set on a FeedFilter handed to ListPublic would be silently ignored. Keeping
// them in a type only SearchPublic accepts means that mistake cannot compile.
type SearchFilter struct {
	FeedFilter
	// DurationMin/DurationMax bound the video length in SECONDS, inclusive. The
	// UI renders PeerTube's short/medium/long buckets on top of this, but the
	// API takes a range because ranges compose and buckets do not. A video whose
	// duration is unknown fails either bound rather than passing it.
	DurationMin *int32
	DurationMax *int32
	// PublishedAfter/PublishedBefore bound the publish time, inclusive.
	PublishedAfter  *time.Time
	PublishedBefore *time.Time
	// TagsAllOf demands every listed tag; TagsOneOf demands at least one. Both
	// are matched against the stored (lowercased) tag set and are independent of
	// the single Tag field, which stays for compatibility. Either set excludes
	// remote videos, which carry no local tags.
	TagsAllOf []string
	TagsOneOf []string
}

// Narrows reports whether the filter uses any predicate BEYOND the
// tag/category/language facets vidra-search itself accepts. It is the routing
// question the search handler asks: the search service ranks and pages over a
// corpus it filtered itself, so a filter it has never heard of cannot be
// honoured by post-filtering its truncated id list without lying about recall.
// When this is true the request must take the local SQL path, where the
// predicate is real.
func (f SearchFilter) Narrows() bool {
	return f.DurationMin != nil || f.DurationMax != nil ||
		f.PublishedAfter != nil || f.PublishedBefore != nil ||
		len(f.TagsAllOf) > 0 || len(f.TagsOneOf) > 0
}

// searchParams builds the shared bound arguments for the list and count
// queries. Both call it so the two WHERE clauses cannot drift: the moment they
// do, the total stops describing the page.
func (f SearchFilter) searchParams(query string, viewer pgtype.UUID) sqlcgen.CountSearchPublicVideosParams {
	return sqlcgen.CountSearchPublicVideosParams{
		Query:           query,
		ViewerID:        viewer,
		Tag:             nilIfEmpty(strings.ToLower(f.Tag)),
		Category:        nilIfEmpty(f.Category),
		Language:        nilIfEmpty(f.Language),
		License:         nilIfEmpty(f.License),
		TagsAllOf:       lowerTags(f.TagsAllOf),
		TagsOneOf:       lowerTags(f.TagsOneOf),
		HideSensitive:   f.HideSensitive,
		DurationMin:     f.DurationMin,
		DurationMax:     f.DurationMax,
		PublishedAfter:  nullableTime(f.PublishedAfter),
		PublishedBefore: nullableTime(f.PublishedBefore),
	}
}

// lowerTags lowercases a tag set, returning nil (the SQL "no filter" sentinel)
// for an empty one. Tags are stored lowercased, so an unlowered value would
// simply never match.
func lowerTags(tags []string) []string {
	if len(tags) == 0 {
		return nil
	}
	out := make([]string, 0, len(tags))
	for _, t := range tags {
		out = append(out, strings.ToLower(t))
	}
	return out
}

// nullableTime maps an optional timestamp onto the pgtype the query wants; nil
// is SQL NULL, which every timestamp predicate reads as "no filter".
func nullableTime(t *time.Time) pgtype.Timestamptz {
	if t == nil {
		return pgtype.Timestamptz{}
	}
	return pgtype.Timestamptz{Time: *t, Valid: true}
}

// searchHasTrigram reports whether a search query contains a run of three
// letters or digits, the shortest text pg_trgm can turn into a trigram for an
// unanchored ILIKE. The index-driven statements cost in proportion to what
// they match only when it does; without one they walk the whole GIN index,
// which measured slower than reading the corpus (a two-letter query's count:
// ~530 ms against ~310 ms on 200k videos). % and _ are LIKE wildcards and \
// the escape on this path, so they end a run like any other non-word byte.
// Erring towards false only costs speed: both forms return the same rows.
func searchHasTrigram(q string) bool {
	run := 0
	for _, r := range q {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			run = 0
			continue
		}
		if run++; run == 3 {
			return true
		}
	}
	return false
}

// searchRows runs the local search page, choosing the index-driven statement
// or the corpus scan by cost alone (searchHasTrigram); the rows are the same.
func (s *Service) searchRows(ctx context.Context, arg sqlcgen.SearchPublicVideosParams) ([]sqlcgen.SearchPublicVideosRow, error) {
	if searchHasTrigram(arg.Query) {
		return s.repo.SearchPublicVideos(ctx, arg)
	}
	scanned, err := s.repo.SearchPublicVideosScan(ctx, sqlcgen.SearchPublicVideosScanParams(arg))
	if err != nil {
		return nil, err
	}
	rows := make([]sqlcgen.SearchPublicVideosRow, len(scanned))
	for i, r := range scanned {
		rows[i] = sqlcgen.SearchPublicVideosRow(r)
	}
	return rows, nil
}

// countSearchRows is searchRows' total, routed the same way. arg.StopAfter is
// set (countStop).
func (s *Service) countSearchRows(ctx context.Context, arg sqlcgen.CountSearchPublicVideosParams) (Total, error) {
	var n int64
	var err error
	if searchHasTrigram(arg.Query) {
		n, err = s.repo.CountSearchPublicVideos(ctx, arg)
	} else {
		n, err = s.repo.CountSearchPublicVideosScan(ctx, sqlcgen.CountSearchPublicVideosScanParams(arg))
	}
	if err != nil {
		return Total{}, err
	}
	return totalFrom(n, arg.StopAfter), nil
}

// SearchPublic returns public, published videos whose title matches query
// (case-insensitive substring), paginated, with discovery-card data. Ingested
// federated remote videos are UNIONed in by title match, flagged remote
// (remote-content §4). Optional tag/category/language facet filters narrow the
// local results (mirroring the feed); any active taxonomy filter excludes remote
// videos (they carry no local taxonomy), while the duration and publish-window
// filters apply to both arms. sort must be one of SearchSorts() — the caller
// validates it, along with query, limit, and offset.
func (s *Service) SearchPublic(ctx context.Context, query string, filter SearchFilter, sort string, viewerID uuid.UUID, viewerAuthed bool, limit, offset int32) ([]FeedItem, Total, error) {
	viewer := pgtype.UUID{Bytes: viewerID, Valid: viewerAuthed}
	countArgs := filter.searchParams(query, viewer)
	countArgs.StopAfter = countStop(limit, offset)
	rows, err := s.searchRows(ctx, sqlcgen.SearchPublicVideosParams{
		Query:           countArgs.Query,
		ViewerID:        countArgs.ViewerID,
		Tag:             countArgs.Tag,
		Category:        countArgs.Category,
		Language:        countArgs.Language,
		License:         countArgs.License,
		TagsAllOf:       countArgs.TagsAllOf,
		TagsOneOf:       countArgs.TagsOneOf,
		HideSensitive:   countArgs.HideSensitive,
		DurationMin:     countArgs.DurationMin,
		DurationMax:     countArgs.DurationMax,
		PublishedAfter:  countArgs.PublishedAfter,
		PublishedBefore: countArgs.PublishedBefore,
		Sort:            sort,
		ResultLimit:     limit,
		ResultOffset:    offset,
	})
	if err != nil {
		return nil, Total{}, err
	}
	total, err := s.countSearchRows(ctx, countArgs)
	if err != nil {
		return nil, Total{}, err
	}
	items := make([]FeedItem, 0, len(rows))
	for _, r := range rows {
		it := newFeedItem(r.ID, r.ChannelID, r.Title, r.Description, r.Privacy, r.State, r.CreatedAt, r.UpdatedAt, r.Views, r.HasThumbnail, r.ChannelHandle, r.ChannelDisplayName, r.DurationSeconds, r.IsSensitive, r.SensitiveFlags, r.SensitiveReason, r.ShortCode, r.ListedAt)
		it.AuthorDisplayName = r.AuthorDisplayName
		items = append(items, remoteCard(it, r.Remote, r.Domain, r.WatchUrl, r.StreamUrl))
	}
	return items, total, nil
}

// CountSearchPublic is SearchPublic's total without the page — the count the
// search endpoint needs when vidra-search ranked the page. vidra-search DOES
// now return a corpus size of its own, but that size is not per-viewer: the
// index holds static eligibility and knows nothing about this caller's mutes,
// blocks, or the unlisted owners it cannot see. This count is the number of
// rows the caller could actually be shown, which is what a "N results" label
// has to mean. limit and offset are the page it goes with (see Total).
func (s *Service) CountSearchPublic(ctx context.Context, query string, filter SearchFilter, viewerID uuid.UUID, viewerAuthed bool, limit, offset int32) (Total, error) {
	args := filter.searchParams(query, pgtype.UUID{Bytes: viewerID, Valid: viewerAuthed})
	args.StopAfter = countStop(limit, offset)
	if !viewerAuthed && s.anon != nil {
		args.ViewerID = pgtype.UUID{} // one cache key for every caller without an account
		return s.countSearchPublicAnonymous(ctx, args)
	}
	return s.countSearchRows(ctx, args)
}

// HydrateByIDs resolves a ranked list of video ids to discovery cards under the
// full canonical predicate (search-service W4): the returned cards are in the
// SAME order as ids, with any id that fails visibility (blocked, owner
// unlisted/muted/blocked, sensitive-under-hide, non-public) dropped. This is how
// core hydrates the visibility-safe id list vidra-search returns for
// search/recommendations — the search index never holds per-viewer state.
func (s *Service) HydrateByIDs(ctx context.Context, ids []uuid.UUID, viewerID uuid.UUID, viewerAuthed, hideSensitive bool) ([]FeedItem, error) {
	if len(ids) == 0 {
		return []FeedItem{}, nil
	}
	rows, err := s.repo.ListPublicVideosByIDs(ctx, sqlcgen.ListPublicVideosByIDsParams{
		Ids:           ids,
		ViewerID:      pgtype.UUID{Bytes: viewerID, Valid: viewerAuthed},
		HideSensitive: hideSensitive,
	})
	if err != nil {
		return nil, err
	}
	byID := make(map[uuid.UUID]FeedItem, len(rows))
	for _, r := range rows {
		it := newFeedItem(r.ID, r.ChannelID, r.Title, r.Description, r.Privacy, r.State, r.CreatedAt, r.UpdatedAt, r.Views, r.HasThumbnail, r.ChannelHandle, r.ChannelDisplayName, r.DurationSeconds, r.IsSensitive, r.SensitiveFlags, r.SensitiveReason, r.ShortCode, r.ListedAt)
		it.AuthorDisplayName = r.AuthorDisplayName
		it.Tags = r.Tags
		byID[r.ID] = it
	}
	items := make([]FeedItem, 0, len(rows))
	for _, id := range ids {
		if it, ok := byID[id]; ok {
			items = append(items, it)
		}
	}
	return items, nil
}

// RelatedFallback is the server-side "related videos" fallback (search-service
// W4) used when vidra-search is unavailable or returns nothing: same-channel +
// same-category candidates for the source video, under the full canonical
// predicate, ordered same-channel first then by popularity. category may be nil.
func (s *Service) RelatedFallback(ctx context.Context, videoID, channelID uuid.UUID, category *string, viewerID uuid.UUID, viewerAuthed, hideSensitive bool, limit int32) ([]FeedItem, error) {
	rows, err := s.repo.ListRelatedVideosFallback(ctx, sqlcgen.ListRelatedVideosFallbackParams{
		ChannelID:     channelID,
		ExcludeID:     videoID,
		ViewerID:      pgtype.UUID{Bytes: viewerID, Valid: viewerAuthed},
		HideSensitive: hideSensitive,
		Category:      nilIfEmpty(pgconv.Deref(category)),
		ResultLimit:   limit,
	})
	if err != nil {
		return nil, err
	}
	items := make([]FeedItem, 0, len(rows))
	for _, r := range rows {
		it := newFeedItem(r.ID, r.ChannelID, r.Title, r.Description, r.Privacy, r.State, r.CreatedAt, r.UpdatedAt, r.Views, r.HasThumbnail, r.ChannelHandle, r.ChannelDisplayName, r.DurationSeconds, r.IsSensitive, r.SensitiveFlags, r.SensitiveReason, r.ShortCode, r.ListedAt)
		it.AuthorDisplayName = r.AuthorDisplayName
		items = append(items, it)
	}
	return items, nil
}

// ChannelSortOldest is the only non-default ordering a channel video list
// accepts; anything else means newest first. The channel page offers exactly
// these two chips.
const ChannelSortOldest = "published_at"

// NormalizeChannelSort maps a client ?sort value onto the two orderings the
// channel-video query has CASE branches for. Unknown values fall back to newest
// first, which is what the endpoint did before it took a sort at all.
func NormalizeChannelSort(sort string) string {
	if strings.TrimSpace(sort) == ChannelSortOldest {
		return ChannelSortOldest
	}
	return "-" + ChannelSortOldest
}

// AdminVideo is a video as seen in the admin/moderator videos overview: any
// privacy/state, with the owning channel, view count, and current block status.
// Likes/Comments are the engagement counts the inventory can sort on; they are
// always 0 for federated rows, which carry no local ratings or comments.
type AdminVideo struct {
	ID                 uuid.UUID
	Title              string
	Privacy            string
	State              string
	ChannelHandle      string
	ChannelDisplayName string
	Views              int64
	PublishedAt        time.Time
	DurationSeconds    *int32
	IsLocal            bool
	OriginDomain       string
	WatchURL           string
	IsSensitive        bool
	ExternalLink       bool
	HasThumbnail       bool
	HasOriginal        bool
	HLSCount           int32
	WebVideoCount      int32
	SizeBytes          int64
	Blocked            bool
	// ModerationNote is the stored rejection note (migration 0130) — the staff
	// read-back of the prose the reject dialog collects. Empty for a video that
	// was never rejected, and always empty on a federated row.
	ModerationNote string
	Likes          int64
	Comments       int64
}

// Admin inventory sort keys. Each is accepted bare (ascending) or "-"-prefixed
// (descending), the convention PeerTube uses. The default is AdminSortDefault,
// which reproduces the previous fixed newest-first ordering.
//
// AdminSortPublishedAt is an ALIAS of AdminSortCreatedAt, not a second column:
// videos carry no published_at, and the federated arm of the inventory already
// projects COALESCE(published_at, fetched_at) into created_at. PeerTube's
// originally_published_at key still has no equivalent here: Vidra has the column
// (0119), but it is import-derived and NULL for everything first published on
// this instance, so ordering an inventory by it would sort most of the catalogue
// on an absent value. It is deliberately absent rather than offered as a sort
// that silently degrades on the majority of rows.
const (
	AdminSortCreatedAt   = "-created_at"
	AdminSortPublishedAt = "-published_at"
	AdminSortViews       = "-views"
	AdminSortDuration    = "-duration"
	AdminSortTitle       = "title"
	AdminSortState       = "state"
	AdminSortLikes       = "-likes"
	AdminSortComments    = "-comments"
	AdminSortSizeBytes   = "-size_bytes"

	AdminSortDefault = AdminSortCreatedAt
)

// adminSorts is the closed set the SQL ORDER BY has a CASE branch for. Anything
// outside it must be rejected by the HTTP layer rather than passed through: an
// unrecognised value would fall through every branch and silently produce
// id-DESC order.
var adminSorts = []string{
	"-created_at", "created_at", "-published_at", "published_at",
	"-views", "views", "-duration", "duration",
	"title", "-title", "state", "-state",
	"-likes", "likes", "-comments", "comments",
	"-size_bytes", "size_bytes",
}

// AdminSorts returns the accepted ?sort values for the admin inventory.
func AdminSorts() []string { return append([]string(nil), adminSorts...) }

// adminStates is the videos.state CHECK constraint's value set (migrations
// 0006/0045/0048/0098), and adminPrivacies is videos.privacy's (0006/0074/0160).
var (
	adminStates    = []string{"draft", "processing", "scheduled", "quarantined", "transcoding", "published", "failed"}
	adminPrivacies = []string{"public", "unlisted", "private", "password", PrivacyInternal}
)

// AdminStates and AdminPrivacies are the accepted ?state / ?privacy filter
// values, exported so the HTTP layer validates against the same set the schema
// enforces instead of a second hand-maintained copy.
func AdminStates() []string    { return append([]string(nil), adminStates...) }
func AdminPrivacies() []string { return append([]string(nil), adminPrivacies...) }

// AdminFilter narrows the admin/moderator inventory. Every field is optional:
// the zero value is "no filter" and reproduces the previous unfiltered list.
// The three file-type fields are tri-state POINTERS on purpose — nil means
// "all", not false, or "videos with no HLS" could not be expressed.
type AdminFilter struct {
	Query           string
	States          []string
	Privacies       []string
	Scope           string // "", "all", "local" or "remote"
	Channel         string // exact channel handle (name@domain for remote rows)
	PublishedAfter  *time.Time
	PublishedBefore *time.Time
	HasOriginal     *bool
	HasHLS          *bool
	HasWebFiles     *bool
	Sort            string
}

// adminParams renders the filter as the shared query arguments. ListAdminVideos
// and CountAdminVideos MUST be fed from this one function: the moment their
// predicates diverge the total stops describing the page it labels.
func (f AdminFilter) scope() string {
	if f.Scope == "" {
		return "all"
	}
	return f.Scope
}

func (f AdminFilter) sort() string {
	if f.Sort == "" {
		return AdminSortDefault
	}
	return f.Sort
}

// ListAdmin returns one page of the admin/moderator inventory under filter,
// plus how many videos match the SAME filter. That total is the whole point of
// this call: the admin "All videos" header used to render len(page), so an
// instance with 155k videos reported "100".
func (s *Service) ListAdmin(ctx context.Context, filter AdminFilter, limit, offset int32) ([]AdminVideo, int64, error) {
	rows, err := s.repo.ListAdminVideos(ctx, sqlcgen.ListAdminVideosParams{
		Query:           nilIfEmpty(strings.TrimSpace(filter.Query)),
		States:          filter.States,
		Privacies:       filter.Privacies,
		Scope:           filter.scope(),
		Channel:         nilIfEmpty(strings.TrimSpace(filter.Channel)),
		PublishedAfter:  timestamptz(filter.PublishedAfter),
		PublishedBefore: timestamptz(filter.PublishedBefore),
		HasOriginal:     filter.HasOriginal,
		HasHls:          filter.HasHLS,
		HasWebFiles:     filter.HasWebFiles,
		Sort:            filter.sort(),
		ResultLimit:     limit,
		ResultOffset:    offset,
	})
	if err != nil {
		return nil, 0, err
	}
	total, err := s.repo.CountAdminVideos(ctx, sqlcgen.CountAdminVideosParams{
		Query:           nilIfEmpty(strings.TrimSpace(filter.Query)),
		States:          filter.States,
		Privacies:       filter.Privacies,
		Scope:           filter.scope(),
		Channel:         nilIfEmpty(strings.TrimSpace(filter.Channel)),
		PublishedAfter:  timestamptz(filter.PublishedAfter),
		PublishedBefore: timestamptz(filter.PublishedBefore),
		HasOriginal:     filter.HasOriginal,
		HasHls:          filter.HasHLS,
		HasWebFiles:     filter.HasWebFiles,
	})
	if err != nil {
		return nil, 0, err
	}
	items := make([]AdminVideo, 0, len(rows))
	for _, r := range rows {
		items = append(items, AdminVideo{
			ID:                 r.ID,
			Title:              r.Title,
			Privacy:            r.Privacy,
			State:              r.State,
			ChannelHandle:      r.ChannelHandle,
			ChannelDisplayName: r.ChannelDisplayName,
			Views:              r.Views,
			PublishedAt:        r.CreatedAt,
			DurationSeconds:    r.DurationSeconds,
			IsLocal:            r.IsLocal,
			OriginDomain:       r.OriginDomain,
			WatchURL:           r.WatchUrl,
			IsSensitive:        r.IsSensitive,
			ExternalLink:       r.ExternalLink,
			HasThumbnail:       r.HasThumbnail,
			HasOriginal:        r.HasOriginal,
			HLSCount:           r.HlsCount,
			WebVideoCount:      r.WebVideoCount,
			SizeBytes:          r.SizeBytes,
			Blocked:            r.Blocked,
			ModerationNote:     r.ModerationNote,
			Likes:              r.LikeCount,
			Comments:           r.CommentCount,
		})
	}
	return items, total, nil
}

// nilIfEmpty maps an optional string to a nullable column value: a blank string
// (after trimming) becomes NULL, otherwise the trimmed value.
func nilIfEmpty(s string) *string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return &s
}

// timestamptz maps an optional time to its nullable column value (nil = NULL,
// which COALESCE-updates leave unchanged).
func timestamptz(t *time.Time) pgtype.Timestamptz {
	if t == nil {
		return pgtype.Timestamptz{}
	}
	return pgtype.Timestamptz{Time: *t, Valid: true}
}

// TimePtr converts a nullable database timestamp to a *time.Time for JSON
// views (nil when NULL).
func TimePtr(ts pgtype.Timestamptz) *time.Time {
	if !ts.Valid {
		return nil
	}
	t := ts.Time
	return &t
}
