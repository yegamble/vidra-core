package httpapi

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"

	"github.com/vidra/vidra-core/internal/admin"
	"github.com/vidra/vidra-core/internal/audit"
	"github.com/vidra/vidra-core/internal/observability"
)

// investigatedAccountView is an account inside an investigation. No email: staff
// are comparing accounts, some of which have nothing to do with the matter.
type investigatedAccountView struct {
	ID             string     `json:"id"`
	Username       string     `json:"username"`
	DisplayName    string     `json:"display_name"`
	Role           string     `json:"role"`
	IsOwner        bool       `json:"is_owner"`
	IsActive       bool       `json:"is_active"`
	CreatedAt      time.Time  `json:"created_at"`
	BannedAt       *time.Time `json:"banned_at"`
	SuspendedUntil *time.Time `json:"suspended_until"`
}

type signInDeviceView struct {
	Label       string    `json:"label"`
	FirstSeenAt time.Time `json:"first_seen_at"`
	LastSeenAt  time.Time `json:"last_seen_at"`
}

type linkEvidenceView struct {
	Kind            string    `json:"kind"`
	SharedCount     int64     `json:"shared_count"`
	AccountCount    int64     `json:"account_count"`
	LastSeenAt      time.Time `json:"last_seen_at"`
	OtherLastSeenAt time.Time `json:"other_last_seen_at"`
}

type linkReviewView struct {
	Verdict   string    `json:"verdict"`
	DecidedBy *string   `json:"decided_by"`
	DecidedAt time.Time `json:"decided_at"`
}

type linkedAccountView struct {
	Account  investigatedAccountView `json:"account"`
	Strength *string                 `json:"strength"`
	Evidence []linkEvidenceView      `json:"evidence"`
	Review   *linkReviewView         `json:"review"`
}

// upheldReportView is a report staff accepted. Exists is false once the report was
// deleted along with what it was about; an admin can still delete it by its id.
type upheldReportView struct {
	ReportID   string    `json:"report_id"`
	Exists     bool      `json:"report_exists"`
	TargetType string    `json:"target_type"`
	Reasons    []string  `json:"predefined_reasons"`
	ReportedAt time.Time `json:"reported_at"`
	UpheldAt   time.Time `json:"upheld_at"`
}

type investigationResponse struct {
	Account        investigatedAccountView `json:"account"`
	Devices        []signInDeviceView      `json:"devices"`
	RecordedCount  int64                   `json:"recorded_count"`
	TooCommonCount int64                   `json:"too_common_count"`
	Linked         []linkedAccountView     `json:"linked"`
	LinkedTotal    int64                   `json:"linked_total"`
	IncludesStaff  bool                    `json:"includes_staff"`

	UpheldReports       []upheldReportView `json:"upheld_reports"`
	UpheldReportTotal   int64              `json:"upheld_report_total"`
	RecentReporterCount int64              `json:"recent_reporter_count"`
}

type reviewAccountLinkRequest struct {
	Verdict string `json:"verdict"`
}

func (r reviewAccountLinkRequest) Validate() []FieldError {
	if r.Verdict != admin.LinkConfirmed && r.Verdict != admin.LinkDismissed {
		return []FieldError{{Field: "verdict", Message: "must be one of confirmed, dismissed"}}
	}
	return nil
}

func newInvestigatedAccountView(a admin.AccountSummary) investigatedAccountView {
	return investigatedAccountView{ID: a.ID.String(), Username: a.Username, DisplayName: a.DisplayName, Role: a.Role,
		IsOwner: a.IsOwner, IsActive: a.IsActive, CreatedAt: a.CreatedAt, BannedAt: a.BannedAt, SuspendedUntil: a.SuspendedUntil}
}

// handleInvestigateAccount answers which accounts seem to belong to the same
// person. Reading it is itself the sensitive act, so nothing is returned unless
// the lookup could be recorded.
func (s *Server) handleInvestigateAccount(c *echo.Context) error {
	callerID, callerRole, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	targetID, err := pathUUID(c, "id", "user not found")
	if err != nil {
		return err
	}
	res, err := s.adminsvc.Investigate(c.Request().Context(), callerID, targetID, callerRole)
	if err != nil {
		return s.sanctionError(c, observability.ActionAdminUserInvestigate, callerID, targetID, err)
	}
	if err := s.recordLookup(c, audit.Event{
		Action: observability.ActionAdminUserInvestigate, Result: observability.ResultSuccess, ActorID: callerID.String(),
		Reason:       "target=" + targetID.String() + " linked=" + strconv.FormatInt(res.Total, 10),
		ResourceType: auditResourceUser, ResourceID: targetID.String(),
	}); err != nil {
		return err
	}
	out := investigationResponse{
		Account: newInvestigatedAccountView(res.Account), Devices: make([]signInDeviceView, 0, len(res.Devices)),
		RecordedCount: res.Recorded, TooCommonCount: res.TooCommon,
		Linked: make([]linkedAccountView, 0, len(res.Linked)), LinkedTotal: res.Total, IncludesStaff: res.IncludesStaff,
		UpheldReports: make([]upheldReportView, 0, len(res.Upheld)), UpheldReportTotal: res.UpheldTotal, RecentReporterCount: res.RecentReporters,
	}
	for _, r := range res.Upheld {
		out.UpheldReports = append(out.UpheldReports, upheldReportView{ReportID: r.ReportID.String(), Exists: r.ReportExists,
			TargetType: r.TargetType, Reasons: r.Reasons, ReportedAt: r.ReportedAt, UpheldAt: r.UpheldAt})
	}
	for _, d := range res.Devices {
		out.Devices = append(out.Devices, signInDeviceView{Label: d.Label, FirstSeenAt: d.FirstSeenAt, LastSeenAt: d.LastSeenAt})
	}
	for _, l := range res.Linked {
		v := linkedAccountView{Account: newInvestigatedAccountView(l.Account), Evidence: make([]linkEvidenceView, 0, len(l.Evidence))}
		if l.Strength != "" {
			v.Strength = &l.Strength
		}
		for _, e := range l.Evidence {
			v.Evidence = append(v.Evidence, linkEvidenceView{Kind: e.Kind, SharedCount: e.Shared, AccountCount: e.Accounts,
				LastSeenAt: e.LastSeenAt, OtherLastSeenAt: e.OtherSeenAt})
		}
		if l.Review != nil {
			v.Review = &linkReviewView{Verdict: l.Review.Verdict, DecidedBy: l.Review.DecidedBy, DecidedAt: l.Review.DecidedAt}
		}
		out.Linked = append(out.Linked, v)
	}
	return c.JSON(http.StatusOK, out)
}

// recordLookup writes a sensitive read to the audit log. An error means it was not
// recorded, and the caller must then return nothing it read.
func (s *Server) recordLookup(c *echo.Context, ev audit.Event) error {
	err := errors.New("no durable audit log is wired")
	if s.auditLog != nil {
		err = s.auditEventErr(c, ev)
	}
	if err == nil {
		return nil
	}
	s.logger.ErrorContext(c.Request().Context(), "account lookup withheld: not recorded", "action", ev.Action, "error", err)
	return echo.NewHTTPError(http.StatusServiceUnavailable, "the lookup could not be recorded in the audit log, so it was not done")
}

func (s *Server) handleReviewAccountLink(c *echo.Context) error {
	return s.reviewAccountLink(c, func() (string, error) {
		var in reviewAccountLinkRequest
		err := bindAndValidate(c, &in)
		return in.Verdict, err
	})
}

func (s *Server) handleClearAccountLinkReview(c *echo.Context) error {
	return s.reviewAccountLink(c, func() (string, error) { return "", nil })
}

func (s *Server) reviewAccountLink(c *echo.Context, verdict func() (string, error)) error {
	callerID, callerRole, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	var ids [2]uuid.UUID
	for i, name := range []string{"id", "otherId"} {
		if ids[i], err = pathUUID(c, name, "user not found"); err != nil {
			return err
		}
	}
	if ids[0] == ids[1] {
		return echo.NewHTTPError(http.StatusUnprocessableEntity, "an account cannot be linked to itself")
	}
	v, err := verdict()
	if err != nil {
		return err
	}
	if refused, err := s.adminsvc.ReviewLink(c.Request().Context(), callerID, ids[0], ids[1], v, callerRole); err != nil {
		return s.sanctionError(c, observability.ActionAdminUserLinkReview, callerID, refused, err)
	}
	if v == "" {
		v = "cleared"
	}
	s.auditEvent(c, audit.Event{
		Action: observability.ActionAdminUserLinkReview, Result: observability.ResultSuccess, ActorID: callerID.String(),
		Reason:       "target=" + ids[0].String() + " other=" + ids[1].String() + " verdict=" + v,
		ResourceType: auditResourceUser, ResourceID: ids[0].String(),
	})
	return c.NoContent(http.StatusNoContent)
}
