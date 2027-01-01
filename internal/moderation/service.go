// Package moderation implements abuse reports for vidra-core: a user reports a
// video or comment with a reason, and moderators/admins triage the queue
// (accept/reject with an internal note). It is HTTP-agnostic and testable
// without a server.
package moderation

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vidra/vidra-core/internal/pgconv"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// Report target types and resolution statuses.
const (
	TargetVideo       = "video"
	TargetComment     = "comment"
	TargetAccount     = "account"
	TargetRemoteVideo = "remote_video"
	TargetMessage     = "message"

	StatusOpen = "open"
	// StatusResolved is a QUERY value, not a stored one: a resolved report is
	// accepted or rejected. It exists so the moderation queue can be asked for
	// "everything I already dealt with" in one filter.
	StatusResolved = "resolved"
	StatusAccepted = "accepted"
	StatusRejected = "rejected"
)

// Sentinel errors the HTTP layer maps to status codes.
var (
	// ErrNotFound means no report matches the lookup.
	ErrNotFound = errors.New("moderation: report not found")
	// ErrInvalidTarget means the reported target does not exist.
	ErrInvalidTarget = errors.New("moderation: invalid report target")
	// ErrVideoNotFound means a block targets a video that does not exist.
	ErrVideoNotFound = errors.New("moderation: video not found")
	// ErrRemoteVideoNotFound means a block targets a remote video that does not
	// exist (or was already deleted by its origin).
	ErrRemoteVideoNotFound = errors.New("moderation: remote video not found")
	// ErrCannotReportSelf means a user tried to report their own account.
	ErrCannotReportSelf = errors.New("moderation: cannot report yourself")
)

// Repository is the data access the moderation service needs. *sqlcgen.Queries
// satisfies it directly; tests substitute an in-memory fake.
type Repository interface {
	CreateVideoReport(ctx context.Context, arg sqlcgen.CreateVideoReportParams) (uuid.UUID, error)
	CreateCommentReport(ctx context.Context, arg sqlcgen.CreateCommentReportParams) (uuid.UUID, error)
	CreateAccountReport(ctx context.Context, arg sqlcgen.CreateAccountReportParams) (uuid.UUID, error)
	CreateMessageReport(ctx context.Context, arg sqlcgen.CreateMessageReportParams) (uuid.UUID, error)
	ListReports(ctx context.Context, arg sqlcgen.ListReportsParams) ([]sqlcgen.ListReportsRow, error)
	CountReports(ctx context.Context, arg sqlcgen.CountReportsParams) (int64, error)
	ResolveReport(ctx context.Context, arg sqlcgen.ResolveReportParams) (pgtype.UUID, error)
	CreateRemoteFlagReport(ctx context.Context, arg sqlcgen.CreateRemoteFlagReportParams) (uuid.UUID, error)
	DeleteReport(ctx context.Context, id uuid.UUID) (int64, error)
	BlockVideo(ctx context.Context, arg sqlcgen.BlockVideoParams) (int64, error)
	UnblockVideo(ctx context.Context, videoID uuid.UUID) (int64, error)
	IsVideoBlocked(ctx context.Context, videoID uuid.UUID) (bool, error)
	ListBlockedVideos(ctx context.Context, arg sqlcgen.ListBlockedVideosParams) ([]sqlcgen.ListBlockedVideosRow, error)
	CountBlockedVideos(ctx context.Context) (int64, error)
	// Remote-video moderation (remote-content §8).
	CreateRemoteVideoReport(ctx context.Context, arg sqlcgen.CreateRemoteVideoReportParams) (uuid.UUID, error)
	BlockRemoteVideo(ctx context.Context, arg sqlcgen.BlockRemoteVideoParams) (int64, error)
	UnblockRemoteVideo(ctx context.Context, remoteVideoID uuid.UUID) (int64, error)
	ListBlockedRemoteVideos(ctx context.Context, arg sqlcgen.ListBlockedRemoteVideosParams) ([]sqlcgen.ListBlockedRemoteVideosRow, error)
	CountBlockedRemoteVideos(ctx context.Context) (int64, error)
	// Report message threads (0163).
	GetReportReporterID(ctx context.Context, id uuid.UUID) (pgtype.UUID, error)
	CreateReportMessage(ctx context.Context, arg sqlcgen.CreateReportMessageParams) (sqlcgen.CreateReportMessageRow, error)
	ListReportMessages(ctx context.Context, arg sqlcgen.ListReportMessagesParams) ([]sqlcgen.ListReportMessagesRow, error)
	CountReportMessages(ctx context.Context, reportID uuid.UUID) (int64, error)
	ListMyReports(ctx context.Context, arg sqlcgen.ListMyReportsParams) ([]sqlcgen.ListMyReportsRow, error)
	CountMyReports(ctx context.Context, reporterID uuid.UUID) (int64, error)
}

// Service holds the moderation application logic.
type Service struct {
	repo Repository
}

// NewService builds the moderation service.
func NewService(repo Repository) *Service {
	return &Service{repo: repo}
}

// Item is a report with the reporter's username and target context resolved for
// the moderation queue. Empty strings mean the field is not applicable.
type Item struct {
	ID               uuid.UUID
	TargetType       string
	Reason           string
	Status           string
	ModeratorNote    string
	CreatedAt        time.Time
	ResolvedAt       *time.Time
	ReporterUsername string
	VideoID          string
	VideoTitle       string
	CommentID        string
	CommentBody      string
	// Account-target context (target_type='account'). ReportedUsername is ""
	// when that account was deleted after the report was filed.
	ReportedUserID   string
	ReportedUsername string
	// Remote-video-target context (target_type='remote_video', remote-content
	// §8). Empty when the remote video was deleted after the report was filed.
	RemoteVideoID     string
	RemoteVideoTitle  string
	RemoteVideoDomain string
	// Message-target context (target_type='message', product-decisions.md §14).
	// MessageID is empty once the message row was hard-deleted; MessageBody is the
	// snapshot captured at report time and survives a sender tombstone.
	MessageID   string
	MessageBody string
	// Set only for a remote Flag report (no local reporter; ReporterUsername "").
	RemoteReporterActorURL, RemoteReporterDomain string
	// Optional structure (0170). Reasons is never nil; the range is video-only.
	Reasons                            []string
	VideoStartSeconds, VideoEndSeconds *int32
}

// newReportID normalises the Create*Report result for the Report* methods: a
// genuinely new report returns its id, an idempotent repeat (ON CONFLICT DO
// NOTHING → pgx.ErrNoRows) returns uuid.Nil with no error, so the caller fires
// the staff fan-out only for new reports.
func newReportID(id uuid.UUID, err error) (uuid.UUID, error) {
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, nil
	}
	return id, err
}

// ReportVideo records reporterID's report of a video (idempotent per
// reporter+video). Returns the new report's id, or uuid.Nil when this reporter
// already reported the video. The caller confirms the video is reportable
// first.
func (s *Service) ReportVideo(ctx context.Context, reporterID, videoID uuid.UUID, reason string) (uuid.UUID, error) {
	return s.ReportVideoDetailed(ctx, reporterID, videoID, reason, VideoReportDetail{})
}

// ReportVideoDetailed is ReportVideo with predefined reasons and a timestamp
// range. The caller has validated the detail (VideoReportDetail.ValidateRange
// against the video's duration); the reasons are normalised here.
func (s *Service) ReportVideoDetailed(ctx context.Context, reporterID, videoID uuid.UUID, reason string, d VideoReportDetail) (uuid.UUID, error) {
	return newReportID(s.repo.CreateVideoReport(ctx, sqlcgen.CreateVideoReportParams{
		ReporterID:        reporterID,
		VideoID:           pgconv.UUID(videoID),
		Reason:            reason,
		PredefinedReasons: NormalizeReasons(d.Reasons),
		VideoStartSeconds: d.StartSeconds,
		VideoEndSeconds:   d.EndSeconds,
	}))
}

// ReportComment records reporterID's report of a comment (idempotent per
// reporter+comment; uuid.Nil on a repeat). An unknown comment →
// ErrInvalidTarget.
func (s *Service) ReportComment(ctx context.Context, reporterID, commentID uuid.UUID, reason string, reasons ...string) (uuid.UUID, error) {
	id, err := newReportID(s.repo.CreateCommentReport(ctx, sqlcgen.CreateCommentReportParams{
		ReporterID:        reporterID,
		CommentID:         pgconv.UUID(commentID),
		Reason:            reason,
		PredefinedReasons: NormalizeReasons(reasons),
	}))
	if isForeignKeyViolation(err) {
		return uuid.Nil, ErrInvalidTarget
	}
	return id, err
}

// ReportAccount records reporterID's report of another account (idempotent per
// reporter+account; uuid.Nil on a repeat). Reporting your own account →
// ErrCannotReportSelf; an unknown target user → ErrInvalidTarget.
func (s *Service) ReportAccount(ctx context.Context, reporterID, targetUserID uuid.UUID, reason string, reasons ...string) (uuid.UUID, error) {
	if reporterID == targetUserID {
		return uuid.Nil, ErrCannotReportSelf
	}
	id, err := newReportID(s.repo.CreateAccountReport(ctx, sqlcgen.CreateAccountReportParams{
		ReporterID:        reporterID,
		ReportedUserID:    pgconv.UUID(targetUserID),
		Reason:            reason,
		PredefinedReasons: NormalizeReasons(reasons),
	}))
	if isForeignKeyViolation(err) {
		return uuid.Nil, ErrInvalidTarget
	}
	return id, err
}

// ReportRemoteVideo records reporterID's report of a federated remote video
// (remote-content §8; idempotent per reporter+target; uuid.Nil on a repeat).
// An unknown remote video → ErrInvalidTarget.
func (s *Service) ReportRemoteVideo(ctx context.Context, reporterID, remoteVideoID uuid.UUID, reason string) (uuid.UUID, error) {
	id, err := newReportID(s.repo.CreateRemoteVideoReport(ctx, sqlcgen.CreateRemoteVideoReportParams{
		ReporterID:    reporterID,
		RemoteVideoID: pgconv.UUID(remoteVideoID),
		Reason:        reason,
	}))
	if isForeignKeyViolation(err) {
		return uuid.Nil, ErrInvalidTarget
	}
	return id, err
}

// ReportMessage records reporterID's report of a direct-message message
// (product-decisions.md §14; idempotent per reporter+message; uuid.Nil on a
// repeat). bodySnapshot is the message body captured at report time so the
// moderator keeps context even after a sender tombstone. The caller has
// confirmed the reporter is a participant of the message's conversation.
func (s *Service) ReportMessage(ctx context.Context, reporterID, messageID uuid.UUID, bodySnapshot, reason string, reasons ...string) (uuid.UUID, error) {
	id, err := newReportID(s.repo.CreateMessageReport(ctx, sqlcgen.CreateMessageReportParams{
		ReporterID:          reporterID,
		MessageID:           pgconv.UUID(messageID),
		MessageBodySnapshot: bodySnapshot,
		Reason:              reason,
		PredefinedReasons:   NormalizeReasons(reasons),
	}))
	if isForeignKeyViolation(err) {
		return uuid.Nil, ErrInvalidTarget
	}
	return id, err
}

// RemoteReport is a report another instance filed through an inbound
// ActivityPub Flag. The reporter is the remote actor, never a local user.
type RemoteReport struct {
	FlagActivityID, ActorURL, Domain string // the Flag id + target is the idempotency key
	TargetType                       string // TargetVideo, TargetComment or TargetAccount
	TargetID                         uuid.UUID
	Reason                           string
	PredefinedReasons                []string // unknown values are dropped
}

// ReportFromRemote files r (idempotent per Flag + target; uuid.Nil on a
// repeat). Another target type, or an unknown target → ErrInvalidTarget.
func (s *Service) ReportFromRemote(ctx context.Context, r RemoteReport) (uuid.UUID, error) {
	arg := sqlcgen.CreateRemoteFlagReportParams{TargetType: r.TargetType, Reason: r.Reason,
		PredefinedReasons: NormalizeReasons(r.PredefinedReasons),
		ActorUrl:          r.ActorURL, Domain: r.Domain, FlagActivityID: r.FlagActivityID}
	switch target := pgconv.UUID(r.TargetID); r.TargetType {
	case TargetVideo:
		arg.VideoID = target
	case TargetComment:
		arg.CommentID = target
	case TargetAccount:
		arg.ReportedUserID = target
	default:
		return uuid.Nil, ErrInvalidTarget
	}
	id, err := newReportID(s.repo.CreateRemoteFlagReport(ctx, arg))
	if isForeignKeyViolation(err) {
		return uuid.Nil, ErrInvalidTarget
	}
	return id, err
}

// List returns the moderation queue, newest first, together with how many
// reports match the same status filter (so a caller can tell "last page" from
// "there is more"). status is the exact lifecycle state to show, or "" for all
// of them — it used to be an openOnly bool, which made ?status=resolved
// indistinguishable from no filter. The caller clamps limit/offset.
func (s *Service) List(ctx context.Context, status, reason string, limit, offset int32) ([]Item, int64, error) {
	filter := nilIfEmpty(status)
	reasonFilter := nilIfEmpty(reason)
	rows, err := s.repo.ListReports(ctx, sqlcgen.ListReportsParams{
		Status:           filter,
		PredefinedReason: reasonFilter,
		ResultLimit:      limit,
		ResultOffset:     offset,
	})
	if err != nil {
		return nil, 0, err
	}
	total, err := s.repo.CountReports(ctx, sqlcgen.CountReportsParams{Status: filter, PredefinedReason: reasonFilter})
	if err != nil {
		return nil, 0, err
	}
	items := make([]Item, 0, len(rows))
	for _, r := range rows {
		items = append(items, newItem(r))
	}
	return items, total, nil
}

// Get returns one report from the moderation queue, whatever its status: a
// notification keeps pointing at a report after it is resolved. An unknown id
// is ErrNotFound.
func (s *Service) Get(ctx context.Context, id uuid.UUID) (Item, error) {
	rows, err := s.repo.ListReports(ctx, sqlcgen.ListReportsParams{ReportID: pgconv.UUID(id), ResultLimit: 1})
	if err != nil {
		return Item{}, err
	}
	if len(rows) == 0 {
		return Item{}, ErrNotFound
	}
	return newItem(rows[0]), nil
}

func newItem(r sqlcgen.ListReportsRow) Item {
	return Item{
		ID:                r.ID,
		TargetType:        r.TargetType,
		Reason:            r.Reason,
		Status:            r.Status,
		ModeratorNote:     r.ModeratorNote,
		CreatedAt:         r.CreatedAt,
		ResolvedAt:        pgconv.TimeOrNil(r.ResolvedAt),
		ReporterUsername:  r.ReporterUsername,
		VideoID:           uuidString(r.VideoID),
		VideoTitle:        pgconv.Deref(r.VideoTitle),
		CommentID:         uuidString(r.CommentID),
		CommentBody:       pgconv.Deref(r.CommentBody),
		ReportedUserID:    uuidString(r.ReportedUserID),
		ReportedUsername:  pgconv.Deref(r.ReportedUsername),
		RemoteVideoID:     uuidString(r.RemoteVideoID),
		RemoteVideoTitle:  pgconv.Deref(r.RemoteVideoTitle),
		RemoteVideoDomain: pgconv.Deref(r.RemoteVideoDomain),
		MessageID:         uuidString(r.MessageID),
		MessageBody:       r.MessageBodySnapshot,
		Reasons:           r.PredefinedReasons,
		VideoStartSeconds: r.VideoStartSeconds,
		VideoEndSeconds:   r.VideoEndSeconds,

		RemoteReporterActorURL: pgconv.Deref(r.RemoteReporterActorUrl),
		RemoteReporterDomain:   pgconv.Deref(r.RemoteReporterDomain),
	}
}

// Resolve marks a report accepted/rejected with a moderator note and returns
// the reporter's user id (uuid.Nil for a remote Flag report) so the caller can
// notify them (best-effort). status must be StatusAccepted or StatusRejected (validated by the caller). An
// unknown id → ErrNotFound.
func (s *Service) Resolve(ctx context.Context, moderatorID, reportID uuid.UUID, status, note string) (uuid.UUID, error) {
	reporterID, err := s.repo.ResolveReport(ctx, sqlcgen.ResolveReportParams{
		ID:            reportID,
		Status:        status,
		ModeratorNote: note,
		ResolvedBy:    pgconv.UUID(moderatorID),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, ErrNotFound
		}
		return uuid.Nil, err
	}
	return uuid.UUID(reporterID.Bytes), nil // zero (uuid.Nil) when NULL
}

// Delete hard-deletes a report row (admin purge; moderators only resolve).
// Idempotent, matching the other admin deletes (watched words, video unblock):
// an unknown report is a no-op, and one that went with its content still leaves the
// account's record (0224). Notifications referencing it cascade away (0042 FK).
func (s *Service) Delete(ctx context.Context, reportID uuid.UUID) error {
	_, err := s.repo.DeleteReport(ctx, reportID)
	return err
}

// BlockVideo blocks a video so it is removed from public surfaces, recording the
// reason and the acting moderator. Idempotent (re-blocking updates the reason). A
// non-existent video → ErrVideoNotFound.
func (s *Service) BlockVideo(ctx context.Context, moderatorID, videoID uuid.UUID, reason string) error {
	_, err := s.repo.BlockVideo(ctx, sqlcgen.BlockVideoParams{
		VideoID:   videoID,
		Reason:    reason,
		BlockedBy: pgconv.UUID(moderatorID),
	})
	if isForeignKeyViolation(err) {
		return ErrVideoNotFound
	}
	return err
}

// UnblockVideo lifts a video's block (idempotent: unblocking a video that is not
// blocked is a no-op) and reports whether a block was actually LIFTED. The
// caller needs that distinction rather than just the error: the route is
// idempotent, and the creator's "your video is available again" notice must
// fire on the call that changed something and on no other, or a moderator
// double-clicking the button puts two of them in an inbox.
func (s *Service) UnblockVideo(ctx context.Context, videoID uuid.UUID) (bool, error) {
	n, err := s.repo.UnblockVideo(ctx, videoID)
	return n > 0, err
}

// IsBlocked reports whether a video is currently blocked.
func (s *Service) IsBlocked(ctx context.Context, videoID uuid.UUID) (bool, error) {
	return s.repo.IsVideoBlocked(ctx, videoID)
}

// BlockedItem is a currently-blocked video with the context a moderator needs to
// review the block-list: the video title + current privacy/state, the owning
// channel, the block reason, who blocked it, and when. BlockedByUsername is ""
// when that moderator's account was deleted.
type BlockedItem struct {
	VideoID            uuid.UUID
	Title              string
	Privacy            string
	State              string
	ChannelHandle      string
	ChannelDisplayName string
	Reason             string
	BlockedByUsername  string
	BlockedAt          time.Time
}

// ListBlocked returns currently-blocked videos, newest block first, with the
// total matching the same query. The caller clamps limit/offset.
func (s *Service) ListBlocked(ctx context.Context, limit, offset int32) ([]BlockedItem, int64, error) {
	rows, err := s.repo.ListBlockedVideos(ctx, sqlcgen.ListBlockedVideosParams{
		ResultLimit:  limit,
		ResultOffset: offset,
	})
	if err != nil {
		return nil, 0, err
	}
	total, err := s.repo.CountBlockedVideos(ctx)
	if err != nil {
		return nil, 0, err
	}
	items := make([]BlockedItem, 0, len(rows))
	for _, r := range rows {
		items = append(items, BlockedItem{
			VideoID:            r.VideoID,
			Title:              r.Title,
			Privacy:            r.Privacy,
			State:              r.State,
			ChannelHandle:      r.ChannelHandle,
			ChannelDisplayName: r.ChannelDisplayName,
			Reason:             r.Reason,
			BlockedByUsername:  pgconv.Deref(r.BlockedByUsername),
			BlockedAt:          r.BlockedAt,
		})
	}
	return items, total, nil
}

// BlockRemoteVideo hides a federated remote video from all local surfaces
// (subscriptions feed, search, scope=all discovery, and the remote-watch
// detail), recording the reason and the acting moderator (remote-content §8).
// Idempotent (re-blocking updates the reason). A non-existent remote video →
// ErrRemoteVideoNotFound.
func (s *Service) BlockRemoteVideo(ctx context.Context, moderatorID, remoteVideoID uuid.UUID, reason string) error {
	_, err := s.repo.BlockRemoteVideo(ctx, sqlcgen.BlockRemoteVideoParams{
		RemoteVideoID: remoteVideoID,
		Reason:        reason,
		BlockedBy:     pgconv.UUID(moderatorID),
	})
	if isForeignKeyViolation(err) {
		return ErrRemoteVideoNotFound
	}
	return err
}

// UnblockRemoteVideo lifts a remote video's block (idempotent).
func (s *Service) UnblockRemoteVideo(ctx context.Context, remoteVideoID uuid.UUID) error {
	_, err := s.repo.UnblockRemoteVideo(ctx, remoteVideoID)
	return err
}

// BlockedRemoteItem is a currently-blocked remote video with the context a
// moderator needs to review the block-list: the title, origin identity, the
// block reason, who blocked it, and when. BlockedByUsername is "" when that
// moderator's account was deleted.
type BlockedRemoteItem struct {
	RemoteVideoID     uuid.UUID
	Title             string
	ObjectURL         string
	WatchURL          string
	ChannelHandle     string
	Domain            string
	Reason            string
	BlockedByUsername string
	BlockedAt         time.Time
}

// ListBlockedRemote returns currently-blocked remote videos, newest block
// first, with the total matching the same query. The caller clamps limit/offset.
func (s *Service) ListBlockedRemote(ctx context.Context, limit, offset int32) ([]BlockedRemoteItem, int64, error) {
	rows, err := s.repo.ListBlockedRemoteVideos(ctx, sqlcgen.ListBlockedRemoteVideosParams{
		ResultLimit:  limit,
		ResultOffset: offset,
	})
	if err != nil {
		return nil, 0, err
	}
	total, err := s.repo.CountBlockedRemoteVideos(ctx)
	if err != nil {
		return nil, 0, err
	}
	items := make([]BlockedRemoteItem, 0, len(rows))
	for _, r := range rows {
		items = append(items, BlockedRemoteItem{
			RemoteVideoID:     r.RemoteVideoID,
			Title:             r.Title,
			ObjectURL:         r.ObjectUrl,
			WatchURL:          r.WatchUrl,
			ChannelHandle:     r.ChannelHandle,
			Domain:            r.Domain,
			Reason:            r.Reason,
			BlockedByUsername: pgconv.Deref(r.BlockedByUsername),
			BlockedAt:         r.BlockedAt,
		})
	}
	return items, total, nil
}

// uuidString renders a (possibly null) pgtype.UUID, "" when null.
func uuidString(u pgtype.UUID) string {
	if !u.Valid {
		return ""
	}
	return uuid.UUID(u.Bytes).String()
}

// isForeignKeyViolation reports whether err is a PostgreSQL foreign-key
// violation (SQLSTATE 23503) — e.g. reporting a comment that does not exist.
func isForeignKeyViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23503"
}

// nilIfEmpty maps an empty filter string to a NULL query parameter ("no
// filter"), so a caller passing "" gets every row rather than rows whose status
// is the empty string.
func nilIfEmpty(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}
