//go:build integration

package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

func TestAccountAppeals(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	st, err := New(ctx, dsn(t))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer st.Close()
	q := sqlcgen.New(st.Pool)
	seed := func(role string) uuid.UUID {
		t.Helper()
		name := "appeal-" + uuid.NewString()[:8]
		var id uuid.UUID
		if err := st.Pool.QueryRow(ctx, `INSERT INTO users (username, email, password_hash, role)
			VALUES ($1, $2, '', $3) RETURNING id`, name, name+"@example.test", role).Scan(&id); err != nil {
			t.Fatalf("seed: %v", err)
		}
		t.Cleanup(func() { _, _ = st.Pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, id) })
		return id
	}
	appeal := func(user uuid.UUID) (sanction, id uuid.UUID) {
		t.Helper()
		s, err := q.CreateAccountSanction(ctx, sqlcgen.CreateAccountSanctionParams{UserID: user, Kind: "warning", Reason: "r", InternalNote: "n"})
		if err != nil {
			t.Fatalf("sanction: %v", err)
		}
		a, err := q.CreateAccountAppeal(ctx, sqlcgen.CreateAccountAppealParams{SanctionID: s.ID, Message: "m"})
		if err != nil {
			t.Fatalf("appeal: %v", err)
		}
		return s.ID, a.ID
	}
	// told reports whether user has a notification of typ about the appeal.
	told := func(user, id uuid.UUID, typ string) bool {
		t.Helper()
		var n int
		if err := st.Pool.QueryRow(ctx, `SELECT count(*) FROM notifications WHERE user_id = $1 AND appeal_id = $2 AND type = $3`, user, id, typ).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 1 {
			t.Errorf("%s delivered %d times", typ, n)
		}
		return n == 1
	}
	listed := func(id uuid.UUID, waiting, ordinary bool) bool {
		t.Helper()
		rows, err := q.ListAccountAppeals(ctx, sqlcgen.ListAccountAppealsParams{WaitingOnly: waiting, OrdinaryOnly: ordinary, ResultLimit: 1000})
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			if r.ID == id {
				return true
			}
		}
		return false
	}
	user, mod, mod2, adm := seed("user"), seed("moderator"), seed("moderator"), seed("admin")

	sanction, id := appeal(user)
	if _, err := q.CreateAccountAppeal(ctx, sqlcgen.CreateAccountAppealParams{SanctionID: sanction, Message: "again"}); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("second appeal = %v, want no rows", err)
	}
	for range 2 {
		if _, err := q.NotifyStaffOfNewAppeal(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	if !told(mod, id, "new_appeal") || !told(adm, id, "new_appeal") || told(user, id, "new_appeal") {
		t.Error("a user's appeal must reach moderators and admins, not the appellant")
	}
	_, staffID := appeal(mod)
	if _, err := q.NotifyStaffOfNewAppeal(ctx, staffID); err != nil {
		t.Fatal(err)
	}
	if told(mod, staffID, "new_appeal") || told(mod2, staffID, "new_appeal") || !told(adm, staffID, "new_appeal") {
		t.Error("a moderator's appeal must reach admins only")
	}
	if listed(staffID, true, true) || !listed(staffID, true, false) || !listed(id, true, true) {
		t.Error("the moderator queue must hold ordinary accounts only")
	}

	if _, err := q.NotifyAppealDecided(ctx, id); err != nil {
		t.Fatal(err)
	}
	if told(user, id, "appeal_decided") {
		t.Error("told of a decision nobody made")
	}
	decide := func() int64 {
		n, err := q.DecideAccountAppeal(ctx, sqlcgen.DecideAccountAppealParams{ID: id, Status: "declined", Reply: "no"})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if first, second := decide(), decide(); first != 1 || second != 0 {
		t.Errorf("decide = %d then %d, want 1 then 0", first, second)
	}
	if _, err := q.NotifyAppealDecided(ctx, id); err != nil {
		t.Fatal(err)
	}
	if !told(user, id, "appeal_decided") {
		t.Error("the appellant was not told")
	}
	if listed(id, true, false) || !listed(id, false, false) {
		t.Error("a decided appeal must leave the waiting list and stay in the full one")
	}
	mine, err := q.ListHolderSanctions(ctx, user)
	if err != nil || len(mine) != 1 || mine[0].AppealStatus == nil || *mine[0].AppealStatus != "declined" || !mine[0].InForce {
		t.Errorf("holder view = %+v, %v", mine, err)
	}
	// Ending a warning settles an appeal nobody answered.
	open, openID := appeal(user)
	if err := q.LiftSanction(ctx, sqlcgen.LiftSanctionParams{ID: open}); err != nil {
		t.Fatal(err)
	}
	if listed(openID, true, false) {
		t.Error("an appeal against an ended warning still waits")
	}
	// Erasing the record erases what was written about it.
	if err := q.DeleteAccountSanctions(ctx, user); err != nil {
		t.Fatal(err)
	}
	if listed(id, false, false) {
		t.Error("the appeal outlived its sanction")
	}
}
