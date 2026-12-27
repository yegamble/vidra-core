package httpapi

import (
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

// appealView is an appeal as its author sees it.
type appealView struct {
	ID        string     `json:"id"`
	Message   string     `json:"message"`
	Status    string     `json:"status"`
	Reply     string     `json:"reply"`
	CreatedAt time.Time  `json:"created_at"`
	DecidedAt *time.Time `json:"decided_at"`
}

// staffAppealView adds who answered it.
type staffAppealView struct {
	appealView
	DecidedBy *string `json:"decided_by"`
}

// mySanctionView is an entry of the caller's own record: no internal note and
// no staff name, so the holder is told what was decided and not by whom.
type mySanctionView struct {
	ID             string      `json:"id"`
	Kind           string      `json:"kind"`
	Reason         string      `json:"reason"`
	HideContent    bool        `json:"hide_content"`
	InForce        bool        `json:"in_force"`
	EndsAt         *time.Time  `json:"ends_at"`
	CreatedAt      time.Time   `json:"created_at"`
	LiftedAt       *time.Time  `json:"lifted_at"`
	AcknowledgedAt *time.Time  `json:"acknowledged_at"`
	Appeal         *appealView `json:"appeal"`
}

type mySanctionListResponse struct {
	Sanctions []mySanctionView `json:"sanctions"`
}

// appealQueueView is one row of the staff queue: the appeal, the account and
// what it is about.
type appealQueueView struct {
	staffAppealView
	UserID       string     `json:"user_id"`
	Username     string     `json:"username"`
	DisplayName  string     `json:"display_name"`
	Kind         string     `json:"kind"`
	Reason       string     `json:"reason"`
	EndsAt       *time.Time `json:"ends_at"`
	SanctionedAt time.Time  `json:"sanctioned_at"`
	SanctionedBy *string    `json:"sanctioned_by"`
}

type appealQueueResponse struct {
	Appeals []appealQueueView `json:"appeals"`
	pageMeta
}

type createAppealRequest struct {
	Message string `json:"message"`
}

func (r createAppealRequest) Validate() []FieldError {
	switch n := utf8.RuneCountInString(strings.TrimSpace(r.Message)); {
	case n == 0:
		return []FieldError{{Field: "message", Message: "is required"}}
	case n > admin.MaxAppealMessageLen:
		return []FieldError{{Field: "message", Message: "must be at most 2000 characters"}}
	}
	return nil
}

type decideAppealRequest struct {
	Decision string `json:"decision"`
	Reply    string `json:"reply"`
}

func (r decideAppealRequest) Validate() []FieldError {
	var out []FieldError
	if r.Decision != "accept" && r.Decision != "decline" {
		out = append(out, FieldError{Field: "decision", Message: "must be one of accept, decline"})
	}
	if utf8.RuneCountInString(strings.TrimSpace(r.Reply)) > admin.MaxAppealReplyLen {
		out = append(out, FieldError{Field: "reply", Message: "must be at most 1000 characters"})
	}
	return out
}

// sanctionAppeal is the appeal on a staff history row, or nil.
func sanctionAppeal(r sqlcgen.ListAccountSanctionsRow) *staffAppealView {
	if !r.AppealID.Valid {
		return nil
	}
	inForce := !r.LiftedAt.Valid && (!r.EndsAt.Valid || r.EndsAt.Time.After(time.Now()))
	return &staffAppealView{
		appealView: appealView{
			ID: uuid.UUID(r.AppealID.Bytes).String(), Message: pgconv.Deref(r.AppealMessage),
			Status: admin.AppealStatus(pgconv.Deref(r.AppealStatus), inForce), Reply: pgconv.Deref(r.AppealReply),
			CreatedAt: r.AppealedAt.Time, DecidedAt: pgconv.TimeOrNil(r.AppealDecidedAt),
		},
		DecidedBy: r.AppealDecidedBy,
	}
}

func newMySanctionView(r sqlcgen.ListHolderSanctionsRow) mySanctionView {
	v := mySanctionView{
		ID: r.ID.String(), Kind: r.Kind, Reason: r.Reason, HideContent: r.HideContent, InForce: r.InForce,
		EndsAt: pgconv.TimeOrNil(r.EndsAt), CreatedAt: r.CreatedAt, LiftedAt: pgconv.TimeOrNil(r.LiftedAt),
		AcknowledgedAt: pgconv.TimeOrNil(r.AcknowledgedAt),
	}
	if r.AppealID.Valid {
		v.Appeal = &appealView{
			ID: uuid.UUID(r.AppealID.Bytes).String(), Message: pgconv.Deref(r.AppealMessage),
			Status: admin.AppealStatus(pgconv.Deref(r.AppealStatus), r.InForce), Reply: pgconv.Deref(r.AppealReply),
			CreatedAt: r.AppealedAt.Time, DecidedAt: pgconv.TimeOrNil(r.AppealDecidedAt),
		}
	}
	return v
}

// handleListMySanctions returns the caller's own warnings, suspensions and bans.
func (s *Server) handleListMySanctions(c *echo.Context) error {
	userID, _, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	rows, err := s.adminsvc.HolderSanctions(c.Request().Context(), userID)
	if err != nil {
		return err
	}
	views := make([]mySanctionView, 0, len(rows))
	for _, r := range rows {
		views = append(views, newMySanctionView(r))
	}
	return c.JSON(http.StatusOK, mySanctionListResponse{Sanctions: views})
}

func (s *Server) handleAcknowledgeWarning(c *echo.Context) error {
	userID, _, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	id, err := pathUUID(c, "id", "warning not found")
	if err != nil {
		return err
	}
	if err := s.adminsvc.AcknowledgeWarning(c.Request().Context(), userID, id); err != nil {
		if errors.Is(err, admin.ErrNotFound) {
			return echo.NewHTTPError(http.StatusNotFound, "warning not found")
		}
		return err
	}
	return c.NoContent(http.StatusNoContent)
}

func (s *Server) handleAppealSanction(c *echo.Context) error {
	userID, _, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	id, err := pathUUID(c, "id", "nothing to appeal here")
	if err != nil {
		return err
	}
	var in createAppealRequest
	if err := bindAndValidate(c, &in); err != nil {
		return err
	}
	return s.fileAppeal(c, userID, id, in.Message, "session")
}

// fileAppeal records an appeal for an account whose holder is already proven,
// and tells staff. via records how: whoever holds the link may not be the holder.
func (s *Server) fileAppeal(c *echo.Context, userID, sanctionID uuid.UUID, message, via string) error {
	ctx := c.Request().Context()
	ap, err := s.adminsvc.Appeal(ctx, userID, sanctionID, message)
	switch {
	case errors.Is(err, admin.ErrNotFound):
		return echo.NewHTTPError(http.StatusNotFound, "nothing to appeal here")
	case errors.Is(err, admin.ErrAlreadyAppealed):
		return echo.NewHTTPError(http.StatusConflict, "you have already appealed this")
	case errors.Is(err, admin.ErrSanctionEnded):
		return echo.NewHTTPError(http.StatusConflict, "this is no longer in force, so there is nothing to appeal")
	case err != nil:
		return err
	}
	s.auditEvent(c, audit.Event{
		Action: observability.ActionAccountAppeal, Result: observability.ResultSuccess, ActorID: userID.String(),
		Reason:       "appeal=" + ap.ID.String() + " via=" + via + " message_len=" + strconv.Itoa(utf8.RuneCountInString(ap.Message)),
		ResourceType: auditResourceUser, ResourceID: userID.String(),
	})
	if s.notifsvc != nil {
		if _, err := s.notifsvc.NotifyNewAppeal(ctx, ap.ID); err != nil {
			s.logger.WarnContext(ctx, "notify staff of new appeal failed", "error", err, "appeal_id", ap.ID)
		}
	}
	return c.NoContent(http.StatusNoContent)
}

type appealTokenRequest struct {
	Token string `json:"token"`
}

func (r appealTokenRequest) Validate() []FieldError {
	if r.Token == "" {
		return []FieldError{{Field: "token", Message: "is required"}}
	}
	return nil
}

type tokenAppealRequest struct {
	Token   string `json:"token"`
	Message string `json:"message"`
}

func (r tokenAppealRequest) Validate() []FieldError {
	return append(appealTokenRequest{r.Token}.Validate(), createAppealRequest{r.Message}.Validate()...)
}

// appealTokenError is one answer for a bad token and for a record that is gone.
func appealTokenError() error {
	return echo.NewHTTPError(http.StatusBadRequest, "invalid or expired appeal link")
}

// handleLookupAppealToken shows the one sanction a token was made for.
func (s *Server) handleLookupAppealToken(c *echo.Context) error {
	var in appealTokenRequest
	if err := bindAndValidate(c, &in); err != nil {
		return err
	}
	userID, sanctionID, err := s.authsvc.ParseAppealToken(in.Token)
	if err != nil {
		return appealTokenError()
	}
	rows, err := s.adminsvc.HolderSanctions(c.Request().Context(), userID)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if r.ID == sanctionID {
			return c.JSON(http.StatusOK, newMySanctionView(r))
		}
	}
	return appealTokenError()
}

func (s *Server) handleAppealWithToken(c *echo.Context) error {
	var in tokenAppealRequest
	if err := bindAndValidate(c, &in); err != nil {
		return err
	}
	userID, sanctionID, err := s.authsvc.ParseAppealToken(in.Token)
	if err != nil {
		s.audit(c, observability.ActionAccountAppeal, observability.ResultFailure, "", "invalid_token")
		return appealTokenError()
	}
	return s.fileAppeal(c, userID, sanctionID, in.Message, "link")
}

func (s *Server) handleListAppeals(c *echo.Context) error {
	_, role, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	status, err := parseEnumParam(c, "status", []string{"waiting", statusFilterAll}, "waiting")
	if err != nil {
		return err
	}
	page := parsePage(c, defaultVideoFeedLimit, maxVideoFeedLimit)
	rows, total, err := s.adminsvc.Appeals(c.Request().Context(), role, status != statusFilterAll, page.Limit32(), page.Offset32())
	if err != nil {
		return err
	}
	views := make([]appealQueueView, 0, len(rows))
	for _, r := range rows {
		views = append(views, appealQueueView{
			staffAppealView: staffAppealView{
				appealView: appealView{ID: r.ID.String(), Message: r.Message, Status: admin.AppealStatus(r.Status, r.InForce),
					Reply: r.Reply, CreatedAt: r.CreatedAt, DecidedAt: pgconv.TimeOrNil(r.DecidedAt)},
				DecidedBy: r.DecidedByUsername,
			},
			UserID: r.UserID.String(), Username: r.Username, DisplayName: r.DisplayName, Kind: r.Kind, Reason: r.Reason,
			EndsAt: pgconv.TimeOrNil(r.EndsAt), SanctionedAt: r.SanctionedAt, SanctionedBy: r.SanctionedBy,
		})
	}
	return c.JSON(http.StatusOK, appealQueueResponse{Appeals: views, pageMeta: page.meta(total)})
}

func (s *Server) handleDecideAppeal(c *echo.Context) error {
	callerID, callerRole, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	id, err := pathUUID(c, "id", "appeal not found")
	if err != nil {
		return err
	}
	var in decideAppealRequest
	if err := bindAndValidate(c, &in); err != nil {
		return err
	}
	ctx := c.Request().Context()
	accepted, reply := in.Decision == "accept", strings.TrimSpace(in.Reply)
	res, err := s.adminsvc.DecideAppeal(ctx, callerID, id, callerRole, accepted, reply)
	switch {
	case errors.Is(err, admin.ErrNotFound):
		return echo.NewHTTPError(http.StatusNotFound, "appeal not found")
	case errors.Is(err, admin.ErrAppealSettled):
		return echo.NewHTTPError(http.StatusConflict, "this appeal no longer needs an answer")
	case errors.Is(err, admin.ErrSelfChange):
		s.auditAdminUserRefusal(c, observability.ActionAdminAppealDecide, callerID, res.User.ID, "self_change")
		return echo.NewHTTPError(http.StatusUnprocessableEntity, "you cannot decide your own appeal")
	case err != nil:
		return s.sanctionError(c, observability.ActionAdminAppealDecide, callerID, res.User.ID, err)
	}
	s.finishSanction(c, observability.ActionAdminAppealDecide, callerID, res.SanctionResult,
		"target="+res.User.ID.String()+" appeal="+id.String()+" kind="+res.Kind+" decision="+in.Decision+
			" reply_len="+strconv.Itoa(utf8.RuneCountInString(reply)))
	if s.notifsvc != nil {
		if _, err := s.notifsvc.NotifyAppealDecided(ctx, id); err != nil {
			s.logger.WarnContext(ctx, "notify of appeal decision failed", "error", err, "appeal_id", id)
		}
	}
	if err := s.authsvc.NotifyAppealDecided(ctx, res.User.Email, auth.AppealNotice{Kind: res.Kind, Accepted: accepted, Reply: reply}); err != nil {
		s.logger.WarnContext(ctx, "appeal decision not delivered", "error", err, "target", res.User.ID.String())
	}
	return c.NoContent(http.StatusNoContent)
}
