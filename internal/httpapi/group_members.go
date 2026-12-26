package httpapi

import (
	"errors"
	"net/http"

	"github.com/labstack/echo/v5"

	"github.com/vidra/vidra-core/internal/audit"
	"github.com/vidra/vidra-core/internal/messaging"
	"github.com/vidra/vidra-core/internal/observability"
)

// handleRemoveConversationMember takes a member out of a group. With the
// caller's own id it is "leave", open to every member; with anyone else's it is
// "remove", for the group's owner alone. Behind requireAuth. A caller who is
// not in the conversation gets 404 whatever else is wrong, so a stranger learns
// nothing about it — and that is what a former member is, the moment they are
// out. Audited: who took whom out of which conversation, never its content.
func (s *Server) handleRemoveConversationMember(c *echo.Context) error {
	userID, _, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	convID, err := pathUUID(c, "id", "conversation not found")
	if err != nil {
		return err
	}
	targetID, err := pathUUID(c, "userId", "member not found")
	if err != nil {
		return err
	}
	action := observability.ActionGroupMemberRemove
	if targetID == userID {
		action = observability.ActionGroupLeave
	}
	if err := s.messagingsvc.RemoveMember(c.Request().Context(), userID, convID, targetID); err != nil {
		switch {
		case errors.Is(err, messaging.ErrNotParticipant):
			return echo.NewHTTPError(http.StatusNotFound, "conversation not found")
		case errors.Is(err, messaging.ErrMemberNotFound):
			return echo.NewHTTPError(http.StatusNotFound, "member not found")
		case errors.Is(err, messaging.ErrNotGroup):
			return echo.NewHTTPError(http.StatusUnprocessableEntity, "only a group conversation has members to remove")
		case errors.Is(err, messaging.ErrNotGroupOwner):
			return echo.NewHTTPError(http.StatusForbidden, "only the group's owner can remove a member")
		}
		return err
	}
	s.auditEvent(c, audit.Event{
		Action: action, Result: observability.ResultSuccess, ActorID: userID.String(),
		ResourceType: "conversation", ResourceID: convID.String(),
		Metadata: []audit.MetadataField{{Key: "member_id", Value: targetID.String()}},
	})
	return c.NoContent(http.StatusNoContent)
}
