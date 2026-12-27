package httpapi

import (
	"context"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// The group half of messagingFakeRepo: what the membership queries do, in memory.

type fakeGroupInfo struct {
	title     string
	createdBy uuid.UUID
	muted     map[uuid.UUID]bool
}

func (f *messagingFakeRepo) kind(conv uuid.UUID) string {
	if f.groups[conv] != nil {
		return "group"
	}
	return "direct"
}

func (f *messagingFakeRepo) CreateGroupConversation(_ context.Context, a sqlcgen.CreateGroupConversationParams) (sqlcgen.CreateGroupConversationRow, error) {
	id, now := uuid.New(), time.Now()
	f.convs[id] = now
	f.groups[id] = &fakeGroupInfo{createdBy: a.CreatedBy}
	if a.Title != nil {
		f.groups[id].title = *a.Title
	}
	return sqlcgen.CreateGroupConversationRow{ID: id, CreatedAt: now, UpdatedAt: now}, nil
}

func (f *messagingFakeRepo) ListConversationMembers(ctx context.Context, ids []uuid.UUID) ([]sqlcgen.ListConversationMembersRow, error) {
	var rows []sqlcgen.ListConversationMembersRow
	for _, id := range ids {
		var creator pgtype.UUID
		if g := f.groups[id]; g != nil {
			creator = pgtype.UUID{Bytes: g.createdBy, Valid: true}
		}
		for _, uid := range f.joined[id] {
			u, _ := f.auth.GetUserByID(ctx, uid)
			rows = append(rows, sqlcgen.ListConversationMembersRow{
				ConversationID: id, UserID: uid, Username: u.Username, DisplayName: u.DisplayName,
				HasAvatar: f.avatars[uid], Kind: f.kind(id), CreatedBy: creator,
			})
		}
	}
	return rows, nil
}

func (f *messagingFakeRepo) SetConversationMuted(_ context.Context, a sqlcgen.SetConversationMutedParams) (int64, error) {
	if f.groups[a.ConversationID] == nil || !f.participants[a.ConversationID][a.UserID] {
		return 0, nil
	}
	if f.groups[a.ConversationID].muted == nil {
		f.groups[a.ConversationID].muted = map[uuid.UUID]bool{}
	}
	f.groups[a.ConversationID].muted[a.UserID] = a.Muted
	return 1, nil
}

// mutedBy reports whether user muted the conversation.
func (f *messagingFakeRepo) mutedBy(conv, user uuid.UUID) bool {
	g := f.groups[conv]
	return g != nil && g.muted[user]
}

func (f *messagingFakeRepo) AddGroupMemberCaughtUp(ctx context.Context, a sqlcgen.AddGroupMemberCaughtUpParams) error {
	return f.AddConversationParticipant(ctx, sqlcgen.AddConversationParticipantParams(a))
}

func (f *messagingFakeRepo) LockGroupConversation(_ context.Context, id uuid.UUID) (uuid.UUID, error) {
	if f.groups[id] == nil {
		return uuid.Nil, pgx.ErrNoRows
	}
	return id, nil
}

func (f *messagingFakeRepo) HasLeftConversation(_ context.Context, a sqlcgen.HasLeftConversationParams) (bool, error) {
	return f.departed[a.ConversationID][a.UserID], nil
}

func (f *messagingFakeRepo) CountConversationParticipants(_ context.Context, id uuid.UUID) (int64, error) {
	return int64(len(f.participants[id])), nil
}

func (f *messagingFakeRepo) RemoveConversationParticipant(_ context.Context, a sqlcgen.RemoveConversationParticipantParams) (int64, error) {
	if !f.participants[a.ConversationID][a.UserID] {
		return 0, nil
	}
	delete(f.participants[a.ConversationID], a.UserID)
	f.joined[a.ConversationID] = slices.DeleteFunc(f.joined[a.ConversationID], func(id uuid.UUID) bool { return id == a.UserID })
	return 1, nil
}

func (f *messagingFakeRepo) LeaveConversation(ctx context.Context, a sqlcgen.LeaveConversationParams) (int64, error) {
	n, err := f.RemoveConversationParticipant(ctx, sqlcgen.RemoveConversationParticipantParams(a))
	if n == 1 {
		if f.departed[a.ConversationID] == nil {
			f.departed[a.ConversationID] = map[uuid.UUID]bool{}
		}
		f.departed[a.ConversationID][a.UserID] = true
	}
	return n, err
}
