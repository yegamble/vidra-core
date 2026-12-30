package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"

	"github.com/vidra/vidra-core/internal/admin"
	"github.com/vidra/vidra-core/internal/audit"
	"github.com/vidra/vidra-core/internal/auth"
	"github.com/vidra/vidra-core/internal/observability"
	"github.com/vidra/vidra-core/internal/pgconv"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// sanctionView is one row of an account's enforcement history. Staff only: it
// carries the internal note.
type sanctionView struct {
	ID             string           `json:"id"`
	Kind           string           `json:"kind"`
	Reason         string           `json:"reason"`
	InternalNote   string           `json:"internal_note"`
	HideContent    bool             `json:"hide_content"`
	EndsAt         *time.Time       `json:"ends_at"`
	CreatedAt      time.Time        `json:"created_at"`
	CreatedBy      *string          `json:"created_by"`
	LiftedAt       *time.Time       `json:"lifted_at"`
	LiftedBy       *string          `json:"lifted_by"`
	AcknowledgedAt *time.Time       `json:"acknowledged_at"`
	SentAt         *time.Time       `json:"sent_at"`
	Appeal         *staffAppealView `json:"appeal"`
}

type sanctionListResponse struct {
	Sanctions []sanctionView `json:"sanctions"`
}

type createSanctionRequest struct {
	Kind            string `json:"kind"`
	Reason          string `json:"reason"`
	InternalNote    string `json:"internal_note"`
	DurationSeconds *int64 `json:"duration_seconds"`
	HideContent     bool   `json:"hide_content"`
	SendToUser      bool   `json:"send_to_user"`
}

func (r createSanctionRequest) Validate() []FieldError {
	var out []FieldError
	reason, note := strings.TrimSpace(r.Reason), strings.TrimSpace(r.InternalNote)
	suspension := r.Kind == admin.SanctionSuspension
	switch r.Kind {
	case admin.SanctionNote:
		if note == "" {
			out = append(out, FieldError{Field: "internal_note", Message: "is required for a note"})
		}
		if reason != "" {
			out = append(out, FieldError{Field: "reason", Message: "is not used by a note"})
		}
	case admin.SanctionWarning, admin.SanctionSuspension, admin.SanctionBan:
		if reason == "" {
			out = append(out, FieldError{Field: "reason", Message: "is required"})
		}
	default:
		return []FieldError{{Field: "kind", Message: "must be one of note, warning, suspension, ban"}}
	}
	if utf8.RuneCountInString(reason) > admin.MaxBanReasonLen {
		out = append(out, FieldError{Field: "reason", Message: "must be at most 500 characters"})
	}
	if utf8.RuneCountInString(note) > admin.MaxSanctionNoteLen {
		out = append(out, FieldError{Field: "internal_note", Message: "must be at most 2000 characters"})
	}
	minSec, maxSec := int64(admin.MinSuspension/time.Second), int64(admin.MaxSuspension/time.Second)
	switch {
	case suspension && (r.DurationSeconds == nil || *r.DurationSeconds < minSec || *r.DurationSeconds > maxSec):
		out = append(out, FieldError{Field: "duration_seconds", Message: "must be between 1 hour and 365 days"})
	case !suspension && r.DurationSeconds != nil:
		out = append(out, FieldError{Field: "duration_seconds", Message: "is only valid for a suspension"})
	}
	if r.SendToUser && r.Kind != admin.SanctionNote {
		out = append(out, FieldError{Field: "send_to_user", Message: "is only valid for a note"})
	}
	if !suspension && r.HideContent {
		out = append(out, FieldError{Field: "hide_content", Message: "is only valid for a suspension"})
	}
	return out
}

func (s *Server) handleListSanctions(c *echo.Context) error {
	callerID, callerRole, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	targetID, err := pathUUID(c, "id", "user not found")
	if err != nil {
		return err
	}
	rows, err := s.adminsvc.Sanctions(c.Request().Context(), callerID, targetID, callerRole)
	if err != nil {
		return s.sanctionError(c, observability.ActionAdminUserSanction, callerID, targetID, err)
	}
	views := make([]sanctionView, 0, len(rows))
	for _, r := range rows {
		views = append(views, sanctionView{
			ID: r.ID.String(), Kind: r.Kind, Reason: r.Reason, InternalNote: r.InternalNote,
			HideContent: r.HideContent, EndsAt: pgconv.TimeOrNil(r.EndsAt), CreatedAt: r.CreatedAt,
			CreatedBy: r.CreatedByUsername, LiftedAt: pgconv.TimeOrNil(r.LiftedAt),
			LiftedBy: r.LiftedByUsername, AcknowledgedAt: pgconv.TimeOrNil(r.AcknowledgedAt),
			SentAt: pgconv.TimeOrNil(r.SentAt), Appeal: sanctionAppeal(r),
		})
	}
	return c.JSON(http.StatusOK, sanctionListResponse{Sanctions: views})
}

func (s *Server) handleCreateSanction(c *echo.Context) error {
	callerID, callerRole, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	targetID, err := pathUUID(c, "id", "user not found")
	if err != nil {
		return err
	}
	var in createSanctionRequest
	if err := bindAndValidate(c, &in); err != nil {
		return err
	}
	res, err := s.adminsvc.Sanction(c.Request().Context(), callerID, targetID, admin.SanctionInput{
		Kind: in.Kind, Reason: in.Reason, Note: in.InternalNote, HideContent: in.HideContent,
		Duration: time.Duration(pgconv.Deref(in.DurationSeconds)) * time.Second, ActorRole: callerRole, Send: in.SendToUser,
	})
	if err != nil {
		return s.sanctionError(c, observability.ActionAdminUserSanction, callerID, targetID, err)
	}
	// Lengths only: both texts are prose about a person.
	reason := "target=" + targetID.String() + " kind=" + in.Kind +
		" reason_len=" + strconv.Itoa(utf8.RuneCountInString(res.Sanction.Reason)) +
		" note_len=" + strconv.Itoa(utf8.RuneCountInString(res.Sanction.InternalNote))
	if in.DurationSeconds != nil {
		reason += " duration_seconds=" + strconv.FormatInt(*in.DurationSeconds, 10) +
			" hide_content=" + strconv.FormatBool(res.Sanction.HideContent)
	}
	if in.SendToUser {
		reason += " sent=true"
	}
	s.finishSanction(c, observability.ActionAdminUserSanction, callerID, res, reason)
	if in.SendToUser && s.notifsvc != nil {
		if err := s.notifsvc.NotifyStaffMessage(c.Request().Context(), targetID); err != nil {
			s.logger.WarnContext(c.Request().Context(), "staff message notice not delivered", "error", err, "target", targetID.String())
		}
	}
	if in.Kind != admin.SanctionNote {
		s.notifySanction(c, res.User, res.Sanction.ID, auth.SanctionNotice{
			Kind: in.Kind, Reason: res.Sanction.Reason, Until: res.Sanction.EndsAt.Time, ContentHidden: res.Sanction.HideContent,
		})
	}
	return c.NoContent(http.StatusNoContent)
}

func (s *Server) handleLiftSuspension(c *echo.Context) error {
	callerID, callerRole, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	targetID, err := pathUUID(c, "id", "user not found")
	if err != nil {
		return err
	}
	res, err := s.adminsvc.LiftSuspension(c.Request().Context(), callerID, targetID, callerRole)
	if err != nil {
		return s.sanctionError(c, observability.ActionAdminUserSuspensionLift, callerID, targetID, err)
	}
	s.finishSanction(c, observability.ActionAdminUserSuspensionLift, callerID, res, "target="+targetID.String())
	if err := s.authsvc.NotifyAccountReinstated(c.Request().Context(), res.User.Email); err != nil {
		s.logger.WarnContext(c.Request().Context(), "sanction notice not delivered", "error", err, "target", targetID.String())
	}
	return c.NoContent(http.StatusNoContent)
}

// finishSanction audits a committed action and queues the mirror re-evaluation
// when the account's content appeared or disappeared.
func (s *Server) finishSanction(c *echo.Context, action string, callerID uuid.UUID, res admin.SanctionResult, reason string) {
	s.auditEvent(c, audit.Event{
		Action: action, Result: observability.ResultSuccess, ActorID: callerID.String(), Reason: reason,
		ResourceType: auditResourceUser, ResourceID: res.User.ID.String(),
	})
	if res.VisibilityChanged {
		s.accountVisibilityChanged(c.Request().Context(), res.User.ID, !res.User.IsActive)
	}
}

// accountVisibilityChanged tells everything that holds a copy of an account's
// public content that it has just been hidden or brought back.
func (s *Server) accountVisibilityChanged(ctx context.Context, userID uuid.UUID, hidden bool) {
	if s.ipfsmirrorsvc != nil {
		if err := s.ipfsmirrorsvc.EnqueueUserReeval(ctx, userID); err != nil {
			s.logger.Warn("ipfs mirror reeval enqueue failed", "user_id", userID, "error", err)
		}
	}
	if s.videosvc != nil {
		s.videosvc.InvalidateAnonymous()
	}
	if hidden {
		s.purgeHiddenAccount(ctx, userID)
	}
}

// notifySanction mails the account holder, best-effort. A suspended or banned
// one also gets a private link to appeal, because they can no longer sign in; a
// warned one still can, and is told inside the site as well.
func (s *Server) notifySanction(c *echo.Context, u sqlcgen.User, sanctionID uuid.UUID, n auth.SanctionNotice) {
	if n.Kind != admin.SanctionWarning {
		token, err := s.authsvc.MailedAppealToken(u.ID, sanctionID)
		if err != nil {
			s.logger.WarnContext(c.Request().Context(), "appeal link not made", "error", err, "target", u.ID.String())
		}
		n.AppealToken = token
	} else if s.notifsvc != nil {
		if err := s.notifsvc.NotifyAccountWarning(c.Request().Context(), u.ID); err != nil {
			s.logger.WarnContext(c.Request().Context(), "in-app warning not delivered", "error", err, "target", u.ID.String())
		}
	}
	if err := s.authsvc.NotifySanction(c.Request().Context(), u.Email, n); err != nil {
		s.logger.WarnContext(c.Request().Context(), "sanction notice not delivered", "error", err, "target", u.ID.String())
	}
}

func (s *Server) sanctionError(c *echo.Context, action string, callerID, targetID uuid.UUID, err error) error {
	refuse := func(code string, out error) error {
		s.auditAdminUserRefusal(c, action, callerID, targetID, code)
		return out
	}
	switch {
	case errors.Is(err, admin.ErrNotFound):
		return echo.NewHTTPError(http.StatusNotFound, "user not found")
	case errors.Is(err, admin.ErrModeratorForbidden):
		return refuse("moderator_forbidden", echo.NewHTTPError(http.StatusForbidden, "moderators can only act on ordinary accounts"))
	case errors.Is(err, admin.ErrOwnerProtected):
		return refuse("owner_protected", &OwnerProtectedError{})
	case errors.Is(err, admin.ErrSelfChange):
		return refuse("self_change", echo.NewHTTPError(http.StatusUnprocessableEntity, "you cannot sanction your own account"))
	case errors.Is(err, admin.ErrAdminProtected):
		return refuse("admin_protected", echo.NewHTTPError(http.StatusUnprocessableEntity, "change this administrator's role before sanctioning the account"))
	case errors.Is(err, admin.ErrDeletedAccount):
		return refuse("deleted_account", echo.NewHTTPError(http.StatusUnprocessableEntity, "this account was deleted"))
	case errors.Is(err, admin.ErrAlreadyBanned):
		return echo.NewHTTPError(http.StatusConflict, "this account is already banned")
	case errors.Is(err, admin.ErrNotSuspended):
		return echo.NewHTTPError(http.StatusConflict, "this account is not suspended")
	}
	return err
}
