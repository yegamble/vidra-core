package httpapi

import (
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"

	"github.com/vidra/vidra-core/internal/audit"
	"github.com/vidra/vidra-core/internal/messaging"
	"github.com/vidra/vidra-core/internal/observability"
	"github.com/vidra/vidra-core/internal/ratelimit"
)

// defaultGroupChangeRateLimit: groups made plus people added, per user per hour.
const defaultGroupChangeRateLimit = 60

// groupChangeRateLimit throttles putting people into groups PER USER. Being
// added to a group is not something the other person agreed to, so the budget
// is what keeps one account from pulling a whole instance into its groups.
func (s *Server) groupChangeRateLimit() echo.MiddlewareFunc {
	return s.limitBy(limitRule{
		resolve: func(c *echo.Context) (*ratelimit.Limiter, string, bool) {
			userID, _, ok := principalFromContext(c)
			if !ok || s.groupChangeLimit == nil {
				return nil, "", false
			}
			return s.groupChangeLimit, "group-change:" + userID.String(), true
		},
		unavailable: "group change rate limiter unavailable, failing open",
		denied:      "you have added a lot of people to groups recently; wait before adding more",
		auditReason: "group_change_rate_limited",
		auditActor: func(c *echo.Context) string {
			userID, _, _ := principalFromContext(c)
			return userID.String()
		},
	})
}

type addConversationMemberRequest struct {
	UserID   string `json:"user_id"`
	Username string `json:"username"`
}

func (r addConversationMemberRequest) Validate() []FieldError {
	id, username := strings.TrimSpace(r.UserID), strings.TrimSpace(r.Username)
	switch {
	case id == "" && username == "":
		return []FieldError{{Field: "user_id", Message: "provide user_id or username"}}
	case id != "" && username != "":
		return []FieldError{{Field: "username", Message: "provide only one of user_id or username"}}
	}
	return nil
}

// handleAddConversationMember puts someone into a group. Behind requireAuth and
// the per-user group budget. Any member may add; the newcomer can read the whole
// conversation. Returns the conversation with its new member list. A caller who
// is not in the conversation gets 404 whatever else is wrong. Audited: who added
// whom to which conversation.
func (s *Server) handleAddConversationMember(c *echo.Context) error {
	userID, _, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	convID, err := pathUUID(c, "id", "conversation not found")
	if err != nil {
		return err
	}
	var in addConversationMemberRequest
	if err := bindAndValidate(c, &in); err != nil {
		return err
	}
	ctx := c.Request().Context()
	// The caller's membership is established before the username is resolved,
	// so a stranger cannot use this route to ask which usernames exist.
	if _, err := s.messagingsvc.GetConversation(ctx, userID, convID); err != nil {
		if errors.Is(err, messaging.ErrNotParticipant) {
			return echo.NewHTTPError(http.StatusNotFound, "conversation not found")
		}
		return err
	}
	var targetID uuid.UUID
	if uname := strings.TrimSpace(in.Username); uname != "" {
		resolved, rerr := s.messagingsvc.ResolveRecipientUsername(ctx, uname)
		if rerr != nil {
			if errors.Is(rerr, messaging.ErrRecipientNotFound) {
				return echo.NewHTTPError(http.StatusNotFound, "user not found")
			}
			return rerr
		}
		targetID = resolved
	} else {
		parsed, perr := uuid.Parse(strings.TrimSpace(in.UserID))
		if perr != nil {
			return &ValidationError{Fields: []FieldError{{Field: "user_id", Message: "must be a valid id"}}}
		}
		targetID = parsed
	}
	if err := s.messagingsvc.AddMember(ctx, userID, convID, targetID); err != nil {
		switch {
		case errors.Is(err, messaging.ErrNotParticipant):
			return echo.NewHTTPError(http.StatusNotFound, "conversation not found")
		case errors.Is(err, messaging.ErrRecipientNotFound):
			return echo.NewHTTPError(http.StatusNotFound, "user not found")
		case errors.Is(err, messaging.ErrNotGroup):
			return echo.NewHTTPError(http.StatusUnprocessableEntity, "people can only be added to a group conversation")
		case errors.Is(err, messaging.ErrGroupFull):
			return echo.NewHTTPError(http.StatusUnprocessableEntity, "this group is full")
		case errors.Is(err, messaging.ErrBlocked):
			return echo.NewHTTPError(http.StatusForbidden, "you cannot add this user")
		case errors.Is(err, messaging.ErrMemberLeft):
			return echo.NewHTTPError(http.StatusConflict, "this person left the group and cannot be added back")
		}
		return err
	}
	s.auditEvent(c, audit.Event{
		Action: observability.ActionGroupMemberAdd, Result: observability.ResultSuccess, ActorID: userID.String(),
		ResourceType: "conversation", ResourceID: convID.String(),
		Metadata: []audit.MetadataField{{Key: "member_id", Value: targetID.String()}},
	})
	it, err := s.messagingsvc.GetConversation(ctx, userID, convID)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, newConversationSummaryView(it))
}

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
	// They can no longer open the group, so its message notifications go with
	// the membership. Best-effort: they are already out, and a failure here
	// must not turn a completed leave or removal into an error.
	if s.notifsvc != nil {
		if nerr := s.notifsvc.ForgetConversation(c.Request().Context(), targetID, convID); nerr != nil {
			s.logger.WarnContext(c.Request().Context(), "drop message notifications failed", "error", nerr, "conversation_id", convID)
		}
	}
	s.auditEvent(c, audit.Event{
		Action: action, Result: observability.ResultSuccess, ActorID: userID.String(),
		ResourceType: "conversation", ResourceID: convID.String(),
		Metadata: []audit.MetadataField{{Key: "member_id", Value: targetID.String()}},
	})
	return c.NoContent(http.StatusNoContent)
}

// distinctOthers parses the ids named for a new conversation and returns them
// once each, in the order given, without the caller.
func distinctOthers(me uuid.UUID, raw []string) ([]uuid.UUID, error) {
	others := make([]uuid.UUID, 0, len(raw))
	for _, r := range raw {
		id, err := uuid.Parse(strings.TrimSpace(r))
		if err != nil {
			return nil, &ValidationError{Fields: []FieldError{{Field: "recipient_ids", Message: "every entry must be a valid id"}}}
		}
		if id != me && !slices.Contains(others, id) {
			others = append(others, id)
		}
	}
	return others, nil
}

// createGroup makes a new group of the caller and the people named. It sends
// nothing and notifies nobody: the group is in the caller's inbox at once and
// in the others' when someone writes in it. Audited: who made which
// conversation and how many people it holds, never who they are or its title.
func (s *Server) createGroup(c *echo.Context, userID uuid.UUID, others []uuid.UUID, title string) error {
	ctx := c.Request().Context()
	conv, err := s.messagingsvc.CreateGroup(ctx, userID, others, title)
	if err != nil {
		switch {
		case errors.Is(err, messaging.ErrRecipientNotFound):
			return echo.NewHTTPError(http.StatusNotFound, "recipient not found")
		case errors.Is(err, messaging.ErrBlocked):
			return echo.NewHTTPError(http.StatusForbidden, "cannot message this user")
		case errors.Is(err, messaging.ErrGroupFull):
			return echo.NewHTTPError(http.StatusUnprocessableEntity, "a group holds at most 20 people, you included")
		case errors.Is(err, messaging.ErrTitleTooLong):
			return &ValidationError{Fields: []FieldError{{Field: "title", Message: "must be at most 80 characters"}}}
		case errors.Is(err, messaging.ErrGroupTooSmall):
			return echo.NewHTTPError(http.StatusUnprocessableEntity, "a group needs at least two other people")
		}
		return err
	}
	s.auditEvent(c, audit.Event{
		Action: observability.ActionGroupCreate, Result: observability.ResultSuccess, ActorID: userID.String(),
		ResourceType: "conversation", ResourceID: conv.ID.String(),
		Metadata: []audit.MetadataField{{Key: "count", Value: strconv.Itoa(len(others) + 1)}},
	})
	it, err := s.messagingsvc.GetConversation(ctx, userID, conv.ID)
	if err != nil {
		return err
	}
	created, updated := unwrittenTimesMasked(conv.CreatedAt, conv.UpdatedAt)
	return c.JSON(http.StatusCreated, conversationView{
		ID: conv.ID.String(), Kind: messaging.KindGroup, Title: it.Title, OtherUserID: it.OtherUserID.String(),
		CreatedAt: created, UpdatedAt: updated,
	})
}

type muteConversationRequest struct {
	Muted *bool `json:"muted"`
}

func (r muteConversationRequest) Validate() []FieldError {
	if r.Muted == nil {
		return []FieldError{{Field: "muted", Message: "is required"}}
	}
	return nil
}

// handleMuteConversation turns the caller's notifications for a group off or
// on. Behind requireAuth. It is the member's own setting: nobody else can see
// it or is affected by it. Unread counts are unchanged; only the notification
// for each new message stops.
func (s *Server) handleMuteConversation(c *echo.Context) error {
	userID, _, err := mustPrincipal(c)
	if err != nil {
		return err
	}
	convID, err := pathUUID(c, "id", "conversation not found")
	if err != nil {
		return err
	}
	var in muteConversationRequest
	if err := bindAndValidate(c, &in); err != nil {
		return err
	}
	if err := s.messagingsvc.SetMuted(c.Request().Context(), userID, convID, *in.Muted); err != nil {
		switch {
		case errors.Is(err, messaging.ErrNotParticipant):
			return echo.NewHTTPError(http.StatusNotFound, "conversation not found")
		case errors.Is(err, messaging.ErrNotGroup):
			return echo.NewHTTPError(http.StatusUnprocessableEntity, "only a group conversation can be muted")
		}
		return err
	}
	return c.NoContent(http.StatusNoContent)
}
