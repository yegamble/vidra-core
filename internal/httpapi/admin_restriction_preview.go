package httpapi

import (
	"net/http"
	"strconv"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/vidra/vidra-core/internal/audit"
	"github.com/vidra/vidra-core/internal/observability"
)

type previewedAccountView struct {
	ID          string               `json:"id"`
	Username    string               `json:"username"`
	DisplayName string               `json:"display_name"`
	CreatedAt   time.Time            `json:"created_at"`
	Tier        string               `json:"tier"`
	Match       penalisedAccountView `json:"match"`
	MatchCount  int64                `json:"match_count"`
	Confirmed   bool                 `json:"confirmed"`
	OpenedAfter bool                 `json:"opened_after"`
	Shared      []string             `json:"shared"`
	Reporters   int64                `json:"reporter_count"`
	Dislikes    int64                `json:"dislike_count"`
	WarnedAt    *time.Time           `json:"warned_at"`
	LapsesAt    *time.Time           `json:"lapses_at"`
}

type penalisedAccountView struct {
	ID       string    `json:"id"`
	Username string    `json:"username"`
	Penalty  string    `json:"penalty"`
	Since    time.Time `json:"since"`
	FirstAt  time.Time `json:"first_penalised_at"`
}

type previewedSpammerView struct {
	ID             string    `json:"id"`
	Username       string    `json:"username"`
	DisplayName    string    `json:"display_name"`
	CreatedAt      time.Time `json:"created_at"`
	Reporters      int64     `json:"reporter_count"`
	Reports        int64     `json:"report_count"`
	LastReportedAt time.Time `json:"last_reported_at"`
}

type restrictionPreviewResponse struct {
	PenalisedCount  int64                  `json:"penalised_count"`
	ComparableCount int64                  `json:"comparable_count"`
	VeryStrongCount int64                  `json:"very_strong_count"`
	ModerateCount   int64                  `json:"moderate_count"`
	WeakCount       int64                  `json:"weak_count"`
	LapsedCount     int64                  `json:"lapsed_count"`
	WaitingCount    int64                  `json:"waiting_count"`
	Accounts        []previewedAccountView `json:"accounts"`
	SevereSpamCount int64                  `json:"severe_spam_count"`
	Spammers        []previewedSpammerView `json:"severe_spam_accounts"`
}

// handlePreviewRestrictions answers whom automatic restrictions would affect. It
// names accounts that seem linked, so like an investigation it returns nothing
// that could not be recorded.
func (s *Server) handlePreviewRestrictions(c *echo.Context) error {
	callerID, _, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	res, err := s.adminsvc.PreviewRestrictions(c.Request().Context())
	if err != nil {
		return err
	}
	if err := s.recordLookup(c, audit.Event{
		Action: observability.ActionAdminRestrictionPreview, Result: observability.ResultSuccess, ActorID: callerID.String(),
		Reason: "listed=" + strconv.Itoa(len(res.Accounts)) + " spam=" + strconv.Itoa(len(res.Spammers)),
	}); err != nil {
		return err
	}
	out := restrictionPreviewResponse{
		PenalisedCount: res.Held, ComparableCount: res.Comparable, VeryStrongCount: res.VeryStrong, ModerateCount: res.Moderate,
		WeakCount: res.Weak, LapsedCount: res.Lapsed, WaitingCount: res.Waiting, Accounts: make([]previewedAccountView, 0, len(res.Accounts)),
		SevereSpamCount: res.SevereSpam, Spammers: make([]previewedSpammerView, 0, len(res.Spammers)),
	}
	for _, a := range res.Spammers {
		out.Spammers = append(out.Spammers, previewedSpammerView{ID: a.ID.String(), Username: a.Username, DisplayName: a.DisplayName,
			CreatedAt: a.CreatedAt, Reporters: a.Reporters, Reports: a.Reports, LastReportedAt: a.LastReportedAt})
	}
	for _, a := range res.Accounts {
		penalty := "suspension"
		if a.HeldBanned {
			penalty = "ban"
		}
		out.Accounts = append(out.Accounts, previewedAccountView{
			ID: a.ID.String(), Username: a.Username, DisplayName: a.DisplayName, CreatedAt: a.CreatedAt, Tier: a.Tier,
			Match:      penalisedAccountView{ID: a.HeldID.String(), Username: a.HeldUsername, Penalty: penalty, Since: a.HeldSince, FirstAt: a.HeldFirstSince},
			MatchCount: a.Matches, Confirmed: a.Confirmed, OpenedAfter: a.OpenedAfter, Shared: append([]string{}, a.Shared...),
			Reporters: a.Reporters, Dislikes: a.Dislikes, WarnedAt: a.WarnedAt, LapsesAt: a.LapsesAt,
		})
	}
	return c.JSON(http.StatusOK, out)
}
