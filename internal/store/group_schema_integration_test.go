//go:build integration

package store

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// The inbox projection joined "the other participant", so a conversation with
// three members came back once per other member, with a total to match. No
// route can create a group yet; this pins what the reads do with one before
// any route can. Against real PostgreSQL: without the opt-in a group is absent
// from the list and count and a pair beside it is still there once; with it a
// group is one row with a matching total, hidden from non-creators until it is
// written in; and the schema refuses a group that is encrypted or that carries
// a pair key.
func TestGroupsInTheInbox(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, err := New(ctx, dsn(t))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer st.Close()
	q := st.Queries()

	ada, bob, cy := seedDMUser(t, st, "ada"), seedDMUser(t, st, "bob"), seedDMUser(t, st, "cy")
	defer func() {
		_, _ = st.Pool.Exec(context.Background(), `DELETE FROM users WHERE id = ANY($1)`, []uuid.UUID{ada, bob, cy})
	}()
	join := func(conv uuid.UUID, users ...uuid.UUID) {
		t.Helper()
		for _, u := range users {
			if err := q.AddConversationParticipant(ctx, sqlcgen.AddConversationParticipantParams{ConversationID: conv, UserID: u}); err != nil {
				t.Fatalf("AddConversationParticipant: %v", err)
			}
		}
	}
	written := func(conv uuid.UUID, from uuid.UUID) {
		t.Helper()
		if _, err := q.CreateMessage(ctx, sqlcgen.CreateMessageParams{ConversationID: conv, SenderID: from, Body: "hello"}); err != nil {
			t.Fatalf("CreateMessage: %v", err)
		}
	}

	key := "group-schema:" + ada.String() + ":" + bob.String()
	direct, err := q.CreateConversation(ctx, &key)
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	var group uuid.UUID
	if err := st.Pool.QueryRow(ctx,
		`INSERT INTO conversations (kind, title, created_by) VALUES ('group', 'Launch', $1) RETURNING id`, ada,
	).Scan(&group); err != nil {
		t.Fatalf("insert group: %v", err)
	}
	defer func() {
		_, _ = st.Pool.Exec(context.Background(), `DELETE FROM conversations WHERE id = ANY($1)`, []uuid.UUID{direct.ID, group})
	}()
	join(direct.ID, ada, bob)
	join(group, ada, bob, cy)
	written(direct.ID, bob)
	written(group, cy)

	// Without the opt-in the inbox is pairs only, exactly as before.
	rows, err := q.ListConversations(ctx, sqlcgen.ListConversationsParams{UserID: ada, ResultLimit: 50})
	if err != nil {
		t.Fatalf("ListConversations: %v", err)
	}
	if len(rows) != 1 || rows[0].ID != direct.ID || rows[0].OtherUserID != bob || rows[0].Kind != "direct" {
		t.Fatalf("one-to-one list = %d rows %+v, want only the direct conversation with bob", len(rows), rows)
	}
	if n, err := q.CountConversations(ctx, sqlcgen.CountConversationsParams{UserID: ada}); err != nil || n != 1 {
		t.Fatalf("CountConversations = %d, %v; want 1", n, err)
	}

	// With it, a group is one row however many members it has. The group ada
	// made and nobody has written in is in her inbox, and in nobody else's.
	var unwritten uuid.UUID
	if err := st.Pool.QueryRow(ctx,
		`INSERT INTO conversations (kind, created_by) VALUES ('group', $1) RETURNING id`, ada,
	).Scan(&unwritten); err != nil {
		t.Fatalf("insert unwritten group: %v", err)
	}
	defer func() {
		_, _ = st.Pool.Exec(context.Background(), `DELETE FROM conversations WHERE id = $1`, unwritten)
	}()
	join(unwritten, ada, bob)
	inbox := func(user uuid.UUID) map[uuid.UUID]sqlcgen.ListConversationsRow {
		t.Helper()
		page, err := q.ListConversations(ctx, sqlcgen.ListConversationsParams{UserID: user, IncludeGroups: true, ResultLimit: 50})
		if err != nil {
			t.Fatalf("ListConversations(groups): %v", err)
		}
		total, err := q.CountConversations(ctx, sqlcgen.CountConversationsParams{UserID: user, IncludeGroups: true})
		if err != nil || int(total) != len(page) {
			t.Fatalf("CountConversations(groups) = %d, %v; the page has %d rows", total, err, len(page))
		}
		byID := map[uuid.UUID]sqlcgen.ListConversationsRow{}
		for _, r := range page {
			byID[r.ID] = r
		}
		if len(byID) != len(page) {
			t.Fatalf("a conversation is listed more than once: %+v", page)
		}
		return byID
	}
	adas, bobs := inbox(ada), inbox(bob)
	if len(adas) != 3 || len(bobs) != 2 {
		t.Fatalf("ada sees %d conversations and bob %d; want 3 (pair, group, her unwritten group) and 2", len(adas), len(bobs))
	}
	if _, ok := bobs[unwritten]; ok {
		t.Fatal("a group nobody has written in is listed for a member who did not make it")
	}
	if g := adas[group]; g.Kind != "group" || g.Title != "Launch" || g.OtherUserID != bob || g.LastMessageBody != "hello" || g.UnreadCount != 1 {
		t.Fatalf("group row = %+v; want kind group, title Launch, bob as its longest-standing other member, one unread", g)
	}
	one, err := q.GetConversationSummary(ctx, sqlcgen.GetConversationSummaryParams{ConversationID: group, UserID: cy})
	if err != nil || one.Kind != "group" || one.UnreadCount != 0 {
		t.Fatalf("group read by id = %+v, %v; want the group, with cy's own message not unread", one, err)
	}
	if _, err := q.GetConversationSummary(ctx, sqlcgen.GetConversationSummaryParams{ConversationID: unwritten, UserID: cy}); err == nil {
		t.Fatal("a group was readable by someone who is not in it")
	}
	if _, err := q.GetConversationSummary(ctx, sqlcgen.GetConversationSummaryParams{ConversationID: direct.ID, UserID: ada}); err != nil {
		t.Fatalf("direct summary: %v", err)
	}
	members, err := q.ListConversationMembers(ctx, []uuid.UUID{group, unwritten})
	if err != nil || len(members) != 5 {
		t.Fatalf("ListConversationMembers = %d rows, %v; want 3 + 2", len(members), err)
	}

	// A send asks who else is in the conversation, and what kind it is.
	others, err := q.ListOtherParticipants(ctx, sqlcgen.ListOtherParticipantsParams{ConversationID: group, UserID: ada})
	if err != nil || len(others) != 2 || others[0].Kind != "group" || others[1].Kind != "group" {
		t.Fatalf("ListOtherParticipants(group) = %+v, %v; want bob and cy, kind group", others, err)
	}
	if got := map[uuid.UUID]bool{others[0].UserID: true, others[1].UserID: true}; !got[bob] || !got[cy] {
		t.Fatalf("ListOtherParticipants(group) = %+v, want bob and cy", others)
	}
	pair, err := q.ListOtherParticipants(ctx, sqlcgen.ListOtherParticipantsParams{ConversationID: direct.ID, UserID: ada})
	if err != nil || len(pair) != 1 || pair[0].UserID != bob || pair[0].Kind != "direct" {
		t.Fatalf("ListOtherParticipants(pair) = %+v, %v; want bob, kind direct", pair, err)
	}

	// Membership order is what removal rights fall back on when the creator leaves.
	var joined time.Time
	if err := st.Pool.QueryRow(ctx,
		`SELECT joined_at FROM conversation_participants WHERE conversation_id = $1 AND user_id = $2`, group, cy,
	).Scan(&joined); err != nil || time.Since(joined) > time.Minute {
		t.Fatalf("joined_at = %v, %v; want the time the member was added", joined, err)
	}

	// Muting is the member's own: it shows on their row and in what a sender
	// sees of them, and on nobody else's. A pair cannot be muted.
	mute := func(conv, user uuid.UUID, on bool) int64 {
		t.Helper()
		n, err := q.SetConversationMuted(ctx, sqlcgen.SetConversationMutedParams{ConversationID: conv, UserID: user, Muted: on})
		if err != nil {
			t.Fatalf("SetConversationMuted: %v", err)
		}
		return n
	}
	if n := mute(group, bob, true); n != 1 {
		t.Fatalf("muting a group = %d rows, want 1", n)
	}
	if n := mute(direct.ID, ada, true); n != 0 {
		t.Fatalf("muting a pair = %d rows, want 0", n)
	}
	for who, want := range map[uuid.UUID]bool{bob: true, cy: false} {
		row, err := q.GetConversationSummary(ctx, sqlcgen.GetConversationSummaryParams{ConversationID: group, UserID: who})
		if err != nil || row.Muted != want {
			t.Fatalf("summary muted = %v, %v; want %v", row.Muted, err, want)
		}
	}
	seen, err := q.ListOtherParticipants(ctx, sqlcgen.ListOtherParticipantsParams{ConversationID: group, UserID: ada})
	if err != nil {
		t.Fatalf("ListOtherParticipants: %v", err)
	}
	for _, o := range seen {
		if o.Muted != (o.UserID == bob) {
			t.Fatalf("a sender sees member %s muted=%v", o.UserID, o.Muted)
		}
	}
	mute(group, bob, false)

	// Leaving deletes the participant row and records the departure in one
	// statement; being removed deletes the row and records nothing.
	departed := func(user uuid.UUID) bool {
		t.Helper()
		var gone bool
		if err := st.Pool.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM conversation_departures WHERE conversation_id = $1 AND user_id = $2)`, group, user,
		).Scan(&gone); err != nil {
			t.Fatalf("departures lookup: %v", err)
		}
		return gone
	}
	member := func(user uuid.UUID) bool {
		t.Helper()
		in, err := q.IsConversationParticipant(ctx, sqlcgen.IsConversationParticipantParams{ConversationID: group, UserID: user})
		if err != nil {
			t.Fatalf("IsConversationParticipant: %v", err)
		}
		return in
	}
	if n, err := q.LeaveConversation(ctx, sqlcgen.LeaveConversationParams{ConversationID: group, UserID: cy}); err != nil || n != 1 {
		t.Fatalf("LeaveConversation = %d, %v; want 1", n, err)
	}
	if member(cy) || !departed(cy) {
		t.Fatalf("after leaving: member=%v departed=%v; want out and recorded", member(cy), departed(cy))
	}
	if n, err := q.LeaveConversation(ctx, sqlcgen.LeaveConversationParams{ConversationID: group, UserID: cy}); err != nil || n != 0 {
		t.Fatalf("leaving twice = %d, %v; want 0", n, err)
	}
	if n, err := q.RemoveConversationParticipant(ctx, sqlcgen.RemoveConversationParticipantParams{ConversationID: group, UserID: bob}); err != nil || n != 1 {
		t.Fatalf("RemoveConversationParticipant = %d, %v; want 1", n, err)
	}
	if member(bob) || departed(bob) {
		t.Fatalf("after removal: member=%v departed=%v; want out and not recorded", member(bob), departed(bob))
	}
	if _, err := q.GetConversationSummary(ctx, sqlcgen.GetConversationSummaryParams{ConversationID: group, UserID: cy}); err == nil {
		t.Fatal("a group was readable by someone who had left it")
	}
	if rows, err := q.ListConversationMembers(ctx, []uuid.UUID{group}); err != nil || len(rows) != 1 || rows[0].UserID != ada || rows[0].Kind != "group" || !rows[0].CreatedBy.Valid {
		t.Fatalf("members after both went = %+v, %v; want ada alone, with the group's creator", rows, err)
	}

	for name, stmt := range map[string]string{
		"encrypted group":     `INSERT INTO conversations (kind, encrypted) VALUES ('group', TRUE)`,
		"group with pair key": `INSERT INTO conversations (kind, dm_key) VALUES ('group', 'group-schema:refused')`,
		"unknown kind":        `INSERT INTO conversations (kind) VALUES ('channel')`,
		"empty title":         `INSERT INTO conversations (kind, title) VALUES ('group', '')`,
	} {
		if _, err := st.Pool.Exec(ctx, stmt); err == nil {
			_, _ = st.Pool.Exec(context.Background(), `DELETE FROM conversations WHERE dm_key = 'group-schema:refused' OR (kind <> 'direct' AND created_by IS NULL)`)
			t.Errorf("%s: the schema accepted it", name)
		}
	}
}
