package httpapi

import (
	"errors"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"

	"github.com/vidra/vidra-core/internal/instancesettings"
	"github.com/vidra/vidra-core/internal/moderation"
	"github.com/vidra/vidra-core/internal/observability"
)

const maxReportReasonLen = 2000

// createReportRequest is the body for reporting a video, comment, account or message.
type createReportRequest struct {
	Reason string `json:"reason"`
	// PeerTube-style predefined reasons (0170).
	Reasons []string `json:"reasons"`
	// Video reports only: an optional timestamp range in whole seconds.
	// int64 on the wire so an out-of-int32 value reaches Validate (422) instead
	// of failing the JSON bind (400).
	StartSeconds *int64 `json:"start_seconds"`
	EndSeconds   *int64 `json:"end_seconds"`
}

func (r createReportRequest) Validate() []FieldError {
	reason := strings.TrimSpace(r.Reason)
	switch {
	case reason == "":
		return []FieldError{{Field: "reason", Message: "is required"}}
	case len(reason) > maxReportReasonLen:
		return []FieldError{{Field: "reason", Message: "must be at most 2000 characters"}}
	}
	for _, x := range r.Reasons {
		if !moderation.IsPredefinedReason(x) {
			return []FieldError{{Field: "reasons", Message: "must be a known reason"}}
		}
	}
	for field, v := range map[string]*int64{"start_seconds": r.StartSeconds, "end_seconds": r.EndSeconds} {
		if v != nil && (*v < math.MinInt32 || *v > math.MaxInt32) {
			return []FieldError{{Field: field, Message: "is out of range"}}
		}
	}
	return nil
}

func (r createReportRequest) videoDetail() moderation.VideoReportDetail {
	narrow := func(v *int64) *int32 { // Validate has bounded it to int32
		if v == nil {
			return nil
		}
		n := int32(*v)
		return &n
	}
	return moderation.VideoReportDetail{Reasons: r.Reasons, StartSeconds: narrow(r.StartSeconds), EndSeconds: narrow(r.EndSeconds)}
}

// videoOnlyRangeError is the 422 for timestamps on a non-video report.
func (r createReportRequest) videoOnlyRangeError() error {
	if r.StartSeconds == nil && r.EndSeconds == nil {
		return nil
	}
	field := "start_seconds"
	if r.StartSeconds == nil {
		field = "end_seconds"
	}
	return &ValidationError{Fields: []FieldError{{Field: field, Message: "timestamps apply to video reports only"}}}
}

// reportEmailAlertsAvailable is the EFFECTIVE report-email gate: a mailer is
// wired AND the runtime setting AND an outbound mail path AND a configured
// operator contact address (an alert nobody can receive is not "on"). Mirrors
// contactFormAvailable, including the explicit nil check and why it is there:
// mailPathConfigured() is no longer the nil guard it once was, and
// notifyStaffOfReport dereferences s.contactMailer straight after asking this.
func (s *Server) reportEmailAlertsAvailable() bool {
	return s.contactMailer != nil &&
		s.mailPathConfigured() &&
		strings.TrimSpace(s.effectiveContactEmail()) != "" &&
		s.settingBool(instancesettings.KeyReportEmailAlertsEnabled, true)
}

// notifyStaffOfReport pushes both halves of the moderation queue's new-report
// signal for a genuinely new report (reportID != uuid.Nil — an idempotent
// repeat never notifies): the in-app new_report staff fan-out, and the
// operator email alert when reportEmailAlertsAvailable. Both are best-effort:
// a notification or mail failure must never fail the report itself.
func (s *Server) notifyStaffOfReport(c *echo.Context, reportID uuid.UUID, targetType, reason string) {
	if reportID == uuid.Nil {
		return
	}
	ctx := c.Request().Context()
	if s.notifsvc != nil {
		if _, err := s.notifsvc.NotifyNewReport(ctx, reportID); err != nil {
			s.logger.WarnContext(ctx, "notify staff of new report failed", "error", err, "report_id", reportID)
		}
	}
	if s.reportEmailAlertsAvailable() {
		queueURL := ""
		if base := strings.TrimRight(s.cfg.PublicBaseURL, "/"); base != "" {
			queueURL = base + "/moderation/reports/" + reportID.String()
		}
		if err := s.contactMailer.SendNewReportAlert(ctx, strings.TrimSpace(s.effectiveContactEmail()),
			targetType, reason, queueURL); err != nil {
			// The mail package's error text never carries addresses or the body.
			s.logger.WarnContext(ctx, "report email alert failed", "error", err, "report_id", reportID)
		}
	}
}

// handleReportVideo files a report against a public, published video. Behind
// requireAuth. A non-public/unpublished or unknown video is 404. Idempotent.
func (s *Server) handleReportVideo(c *echo.Context) error {
	userID, _, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	video, err := s.publicVideo(c)
	if err != nil {
		return err
	}
	var in createReportRequest
	if err := bindAndValidate(c, &in); err != nil {
		return err
	}
	if field, msg := in.videoDetail().ValidateRange(video.MetadataDurationSeconds); field != "" {
		return &ValidationError{Fields: []FieldError{{Field: field, Message: msg}}}
	}
	reportID, err := s.moderationsvc.ReportVideoDetailed(c.Request().Context(), userID, video.ID, strings.TrimSpace(in.Reason), in.videoDetail())
	if err != nil {
		return err
	}
	s.notifyStaffOfReport(c, reportID, moderation.TargetVideo, strings.TrimSpace(in.Reason))
	return c.NoContent(http.StatusNoContent)
}

// handleReportComment files a report against a comment. Behind requireAuth. An
// unknown comment is 404. Idempotent.
func (s *Server) handleReportComment(c *echo.Context) error {
	userID, _, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	commentID, err := pathUUID(c, "id", "comment not found")
	if err != nil {
		return err
	}
	var in createReportRequest
	if err := bindAndValidate(c, &in); err != nil {
		return err
	}
	if err := in.videoOnlyRangeError(); err != nil {
		return err
	}
	reportID, err := s.moderationsvc.ReportComment(c.Request().Context(), userID, commentID, strings.TrimSpace(in.Reason), in.Reasons...)
	if err != nil {
		if errors.Is(err, moderation.ErrInvalidTarget) {
			return echo.NewHTTPError(http.StatusNotFound, "comment not found")
		}
		return err
	}
	s.notifyStaffOfReport(c, reportID, moderation.TargetComment, strings.TrimSpace(in.Reason))
	return c.NoContent(http.StatusNoContent)
}

// handleReportAccount files a report against another user account. Behind
// requireAuth. Reporting yourself is 422; an unknown account is 404. Files nothing
// while the caller's last report of the account is open.
func (s *Server) handleReportAccount(c *echo.Context) error {
	userID, _, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	targetID, err := pathUUID(c, "id", "account not found")
	if err != nil {
		return err
	}
	var in createReportRequest
	if err := bindAndValidate(c, &in); err != nil {
		return err
	}
	if err := in.videoOnlyRangeError(); err != nil {
		return err
	}
	reportID, err := s.moderationsvc.ReportAccount(c.Request().Context(), userID, targetID, strings.TrimSpace(in.Reason), in.Reasons...)
	if err != nil {
		switch {
		case errors.Is(err, moderation.ErrCannotReportSelf):
			return echo.NewHTTPError(http.StatusUnprocessableEntity, "cannot report yourself")
		case errors.Is(err, moderation.ErrInvalidTarget):
			return echo.NewHTTPError(http.StatusNotFound, "account not found")
		}
		return err
	}
	s.notifyStaffOfReport(c, reportID, moderation.TargetAccount, strings.TrimSpace(in.Reason))
	return c.NoContent(http.StatusNoContent)
}

// reportReporterView identifies who filed a report. A remote Flag report sets
// Remote + the actor and domain, and Username carries the domain so an older
// client still names who reported it.
type reportReporterView struct {
	Username string `json:"username"`
	Remote   bool   `json:"remote,omitempty"`
	ActorURL string `json:"actor_url,omitempty"`
	Domain   string `json:"domain,omitempty"`
}

func newReportReporterView(it moderation.Item) reportReporterView {
	if it.RemoteReporterActorURL == "" {
		return reportReporterView{Username: it.ReporterUsername}
	}
	return reportReporterView{Username: it.RemoteReporterDomain, Remote: true,
		ActorURL: it.RemoteReporterActorURL, Domain: it.RemoteReporterDomain}
}

// reportView is the moderation-queue projection of a report. Target context is
// type-dependent and omitted when not applicable.
type reportView struct {
	ID               string             `json:"id"`
	TargetType       string             `json:"target_type"`
	Reason           string             `json:"reason"`
	Status           string             `json:"status"`
	ModeratorNote    string             `json:"moderator_note"`
	CreatedAt        time.Time          `json:"created_at"`
	ResolvedAt       *time.Time         `json:"resolved_at,omitempty"`
	Reporter         reportReporterView `json:"reporter"`
	VideoID          string             `json:"video_id,omitempty"`
	VideoTitle       string             `json:"video_title,omitempty"`
	CommentID        string             `json:"comment_id,omitempty"`
	CommentBody      string             `json:"comment_body,omitempty"`
	ReportedUserID   string             `json:"reported_user_id,omitempty"`
	ReportedUsername string             `json:"reported_username,omitempty"`
	// Remote-video target context (target_type='remote_video').
	RemoteVideoID     string `json:"remote_video_id,omitempty"`
	RemoteVideoTitle  string `json:"remote_video_title,omitempty"`
	RemoteVideoDomain string `json:"remote_video_domain,omitempty"`
	// Message target context (target_type='message'). MessageBody is the
	// snapshot captured at report time — a conversation is private, so it is the
	// only thing a moderator ever sees of the reported message, and it survives
	// the sender deleting it. MessageID empties once the row is hard-deleted.
	MessageID   string `json:"message_id,omitempty"`
	MessageBody string `json:"message_body,omitempty"`
	// Predefined reasons (never null) and the optional reported video range.
	Reasons      []string `json:"reasons"`
	StartSeconds *int32   `json:"start_seconds,omitempty"`
	EndSeconds   *int32   `json:"end_seconds,omitempty"`
}

func newReportView(it moderation.Item) reportView {
	return reportView{
		ID:                it.ID.String(),
		TargetType:        it.TargetType,
		Reason:            it.Reason,
		Status:            it.Status,
		ModeratorNote:     it.ModeratorNote,
		CreatedAt:         it.CreatedAt,
		ResolvedAt:        it.ResolvedAt,
		Reporter:          newReportReporterView(it),
		VideoID:           it.VideoID,
		VideoTitle:        it.VideoTitle,
		CommentID:         it.CommentID,
		CommentBody:       it.CommentBody,
		ReportedUserID:    it.ReportedUserID,
		ReportedUsername:  it.ReportedUsername,
		RemoteVideoID:     it.RemoteVideoID,
		RemoteVideoTitle:  it.RemoteVideoTitle,
		RemoteVideoDomain: it.RemoteVideoDomain,
		MessageID:         it.MessageID,
		MessageBody:       it.MessageBody,
		Reasons:           nonNilStrings(it.Reasons),
		StartSeconds:      it.VideoStartSeconds,
		EndSeconds:        it.VideoEndSeconds,
	}
}

// reportListResponse is the paginated moderation queue.
type reportListResponse struct {
	Reports []reportView `json:"reports"`
	pageMeta
}

// reportStatuses are the accepted ?status values for the moderation queue.
var reportStatuses = []string{moderation.StatusOpen, moderation.StatusResolved, statusFilterAll}

// handleListReports returns the moderation queue with its total. Behind
// requireRole(admin, moderator). ?status is open|resolved|all (default all);
// pagination via ?limit (1–100, default 20) and ?offset.
//
// This used to be `c.QueryParam("status") == "open"`, so ?status=resolved — the
// obvious way to ask for the closed queue — silently returned EVERY report. An
// unrecognised status is now a 400.
func (s *Server) handleListReports(c *echo.Context) error {
	status, err := parseEnumParam(c, "status", reportStatuses, statusFilterAll)
	if err != nil {
		return err
	}
	reason := strings.TrimSpace(c.QueryParam("reason"))
	if reason != "" && !moderation.IsPredefinedReason(reason) {
		return echo.NewHTTPError(http.StatusBadRequest, "reason must be one of "+strings.Join(moderation.PredefinedReasons, ", "))
	}
	page := parsePage(c, defaultVideoFeedLimit, maxVideoFeedLimit)
	items, total, err := s.moderationsvc.List(c.Request().Context(), listFilterValue(status), reason, page.Limit32(), page.Offset32())
	if err != nil {
		return err
	}
	views := make([]reportView, 0, len(items))
	for _, it := range items {
		views = append(views, newReportView(it))
	}
	return c.JSON(http.StatusOK, reportListResponse{Reports: views, pageMeta: page.meta(total)})
}

// handleGetReport returns one report from the moderation queue, open or
// resolved, so a staff notification can open the report it is about. Behind
// requireRole(admin, moderator).
func (s *Server) handleGetReport(c *echo.Context) error {
	id, err := pathUUID(c, "id", "report not found")
	if err != nil {
		return err
	}
	item, err := s.moderationsvc.Get(c.Request().Context(), id)
	if errors.Is(err, moderation.ErrNotFound) {
		return echo.NewHTTPError(http.StatusNotFound, "report not found")
	}
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, newReportView(item))
}

// resolveReportRequest is the body for resolving a report.
type resolveReportRequest struct {
	Status string `json:"status"`
	Note   string `json:"note"`
}

func (r resolveReportRequest) Validate() []FieldError {
	var fes []FieldError
	if r.Status != moderation.StatusAccepted && r.Status != moderation.StatusRejected {
		fes = append(fes, FieldError{Field: "status", Message: "must be 'accepted' or 'rejected'"})
	}
	if len(r.Note) > maxReportReasonLen {
		fes = append(fes, FieldError{Field: "note", Message: "must be at most 2000 characters"})
	}
	return fes
}

// handleResolveReport accepts/rejects a report with an internal note. Behind
// requireRole(admin, moderator). An unknown id is 404. Emits an audit event.
func (s *Server) handleResolveReport(c *echo.Context) error {
	userID, _, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	id, err := pathUUID(c, "id", "report not found")
	if err != nil {
		return err
	}
	var in resolveReportRequest
	if err := bindAndValidate(c, &in); err != nil {
		return err
	}
	ctx := c.Request().Context()
	reporterID, err := s.moderationsvc.Resolve(ctx, userID, id, in.Status, strings.TrimSpace(in.Note))
	if err != nil {
		if errors.Is(err, moderation.ErrNotFound) {
			s.audit(c, observability.ActionReportResolve, observability.ResultFailure, userID.String(), "not_found")
			return echo.NewHTTPError(http.StatusNotFound, "report not found")
		}
		return err
	}
	s.audit(c, observability.ActionReportResolve, observability.ResultSuccess, userID.String(), in.Status)
	// Tell the reporter their report was handled (best-effort; skipped when no
	// notifier is wired, the moderator reported it themselves, or it is remote).
	if s.notifsvc != nil && reporterID != uuid.Nil {
		if nerr := s.notifsvc.NotifyReportResolved(ctx, reporterID, userID, id); nerr != nil {
			s.logger.WarnContext(ctx, "notify report resolved failed", "error", nerr, "report_id", id)
		}
	}
	return c.NoContent(http.StatusNoContent)
}

// handleDeleteReport hard-deletes a report row. Behind requireRole(admin) only —
// moderators resolve reports, admins can purge them. Idempotent like the other
// admin deletes (deleting an unknown id still succeeds); a malformed id is 404. It
// also takes the report off the reported account's record (0224).
// Any notification referencing the report cascades away. Emits an audit event.
func (s *Server) handleDeleteReport(c *echo.Context) error {
	userID, _, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	id, err := pathUUID(c, "id", "report not found")
	if err != nil {
		return err
	}
	if err := s.moderationsvc.Delete(c.Request().Context(), id); err != nil {
		return err
	}
	s.audit(c, observability.ActionReportDelete, observability.ResultSuccess, userID.String(), "report="+id.String())
	return c.NoContent(http.StatusNoContent)
}
