//go:build integration

package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

func seedMoveTarget(ctx context.Context, t *testing.T, q *sqlcgen.Queries, owner uuid.UUID) uuid.UUID {
	t.Helper()
	ch, err := q.CreateChannel(ctx, sqlcgen.CreateChannelParams{
		OwnerID: owner, Handle: "other_" + uuid.NewString()[:8], DisplayName: "Other",
	})
	if err != nil {
		t.Fatal(err)
	}
	return ch.ID
}

// A PATCH can move between the same owner's channels.
func TestUpdateVideoMovesChannel(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	st, err := New(ctx, dsn(t))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(st.Close)
	q := st.Queries()

	ownerA, chA := seedOwnerChannel(ctx, t, st, "mvA")
	_, foreign := seedOwnerChannel(ctx, t, st, "mvB")
	chB := seedMoveTarget(ctx, t, q, ownerA)
	vid := seedPublishedVideo(ctx, t, st, chA, "movable")

	title := "renamed"
	if _, err := q.UpdateVideo(ctx, sqlcgen.UpdateVideoParams{ID: vid, Title: &title}); err != nil {
		t.Fatalf("UpdateVideo (no channel): %v", err)
	}
	row, err := q.GetVideoByID(ctx, vid)
	if err != nil || row.ChannelID != chA || row.OwnerID != ownerA {
		t.Fatalf("unset channel_id moved the video: ch=%s owner=%s err=%v", row.ChannelID, row.OwnerID, err)
	}

	move := func(from, to uuid.UUID) (sqlcgen.Video, error) {
		return q.UpdateVideo(ctx, sqlcgen.UpdateVideoParams{
			ID: vid, FromChannelID: from, ChannelID: pgtype.UUID{Bytes: to, Valid: true},
		})
	}
	for _, invalid := range []uuid.UUID{foreign, uuid.New()} {
		if _, err := move(chA, invalid); !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("foreign or missing target: %v, want no row", err)
		}
	}
	moved, err := move(chA, chB)
	if err != nil || moved.ChannelID != chB {
		t.Fatalf("move: ch=%s err=%v", moved.ChannelID, err)
	}
	if _, err := move(chA, chA); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("stale source: %v, want no row", err)
	}
	row, err = q.GetVideoByID(ctx, vid)
	if err != nil || row.ChannelID != chB || row.OwnerID != ownerA || row.Title != "renamed" {
		t.Fatalf("after move: ch=%s owner=%s title=%q err=%v", row.ChannelID, row.OwnerID, row.Title, err)
	}
}

// A move authorized before the transfer must not take the video back if
// the recipient's acceptance wins the row lock.
func TestVideoMoveRacesAnAccept(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	f := newRaceFixture(ctx, t)
	vid, change := f.offer(ctx, t)
	target := seedMoveTarget(ctx, t, f.q, f.giver)
	tx := f.heldAccept(ctx, t, change)
	defer tx.Rollback(ctx)
	done := blocked(t, func() error {
		_, err := f.q.UpdateVideo(ctx, sqlcgen.UpdateVideoParams{
			ID: vid, FromChannelID: f.giverCh, ChannelID: pgtype.UUID{Bytes: target, Valid: true},
		})
		return err
	})
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := wait(t, done); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("move after transfer: %v, want no row", err)
	}
	if row, err := f.q.GetVideoByID(ctx, vid); err != nil || row.ChannelID != f.tCh {
		t.Errorf("recipient's channel = %s, err=%v", row.ChannelID, err)
	}
}
