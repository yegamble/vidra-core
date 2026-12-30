package httpapi

import (
	"errors"
	"net/http"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/vidra/vidra-core/internal/admin"
	"github.com/vidra/vidra-core/internal/pgconv"
)

// staffMessageView is a note staff sent to the caller. It never says who wrote
// it: the sender is "the moderators".
type staffMessageView struct {
	ID     string     `json:"id"`
	Body   string     `json:"body"`
	SentAt time.Time  `json:"sent_at"`
	ReadAt *time.Time `json:"read_at"`
}

type staffMessageListResponse struct {
	Messages []staffMessageView `json:"messages"`
}

func (s *Server) handleListStaffMessages(c *echo.Context) error {
	userID, _, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	rows, err := s.adminsvc.StaffMessages(c.Request().Context(), userID)
	if err != nil {
		return err
	}
	views := make([]staffMessageView, 0, len(rows))
	for _, r := range rows {
		views = append(views, staffMessageView{ID: r.ID.String(), Body: r.Body, SentAt: r.SentAt.Time, ReadAt: pgconv.TimeOrNil(r.ReadAt)})
	}
	return c.JSON(http.StatusOK, staffMessageListResponse{Messages: views})
}

func (s *Server) handleReadStaffMessages(c *echo.Context) error {
	userID, _, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	id, err := pathUUID(c, "id", "message not found")
	if err != nil {
		return err
	}
	if err := s.adminsvc.MarkStaffMessagesRead(c.Request().Context(), userID, id); err != nil {
		if errors.Is(err, admin.ErrNotFound) {
			return echo.NewHTTPError(http.StatusNotFound, "message not found")
		}
		return err
	}
	return c.NoContent(http.StatusNoContent)
}
