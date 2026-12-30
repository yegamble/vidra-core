//go:build integration

package store

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// Which accounts an investigation names (0222, 0223), how strongly, in which
// order, and that a decision is one per pair and goes with either account.
func TestLinkedAccounts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, err := New(ctx, dsn(t))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(st.Close)
	q := sqlcgen.New(st.Pool)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := st.Pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	names := map[uuid.UUID]string{}
	seed := func(label, role string) uuid.UUID {
		t.Helper()
		name := "ln-" + uuid.NewString()[:8]
		var id uuid.UUID
		if err := st.Pool.QueryRow(ctx, `INSERT INTO users (username, email, password_hash, role)
			VALUES ($1, $2, '', $3) RETURNING id`, name, name+"@example.test", role).Scan(&id); err != nil {
			t.Fatalf("seed: %v", err)
		}
		names[id] = label
		t.Cleanup(func() { _, _ = st.Pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, id) })
		return id
	}
	// Digests are unique to this run, so other tests' rows never match.
	run := strings.ReplaceAll(uuid.NewString(), "-", "")
	saw := func(kind, thing string, ids ...uuid.UUID) {
		t.Helper()
		digest := fmt.Sprintf("%-64s", run+thing)
		for _, id := range ids {
			exec(`INSERT INTO account_fingerprints (user_id, kind, digest) VALUES ($1, $2, $3)`, id, kind, digest)
		}
	}
	me := seed("me", "user")
	device, address, network, banned := seed("device", "user"), seed("address", "user"), seed("network", "user"), seed("banned", "user")
	mod, stranger, deleted, crowd1 := seed("mod", "moderator"), seed("stranger", "user"), seed("deleted", "user"), seed("crowd1", "user")
	saw("device", "d1", me, device, mod)
	saw("address", "a1", me, device, address)
	saw("address", "a2", me, device)
	saw("network", "n1", me, network, banned)
	saw("device", "x", stranger)
	saw("device", "d2", me, deleted)
	exec(`UPDATE users SET deleted_at = now(), is_active = false WHERE id = $1`, deleted)
	exec(`UPDATE users SET is_active = false WHERE id = $1`, banned)
	// Four accounts here stand for a crowd: @crowd is 3 below.
	saw("address", "vpn", me, crowd1, stranger, network)

	list := func(id uuid.UUID, staff bool, limit int32) ([]sqlcgen.ListLinkedAccountsRow, string) {
		t.Helper()
		rows, err := q.ListLinkedAccounts(ctx, sqlcgen.ListLinkedAccountsParams{
			UserID: id, Few: 3, Crowd: 3, MaxAccounts: limit, IncludeStaff: staff})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		var out []string
		for _, r := range rows {
			out = append(out, fmt.Sprintf("%s:%s*%d/%d=%d", names[r.ID], r.Kind, r.Shared, r.Accounts, r.Weight))
		}
		return rows, strings.Join(out, " ")
	}
	const undecided = "device:device*1/3=3 device:address*2/2=3 "
	const rest = "address:address*1/3=2 banned:network*1/3=1 network:network*1/3=1"
	if _, got := list(me, false, 100); got != undecided+rest {
		t.Errorf("a moderator's list = %s", got)
	}
	if rows, got := list(me, true, 100); !strings.Contains(got, "mod:device*1/3=3") || rows[0].Total != 5 {
		t.Errorf("an admin's list = %s", got)
	}
	if rows, got := list(me, false, 1); got != strings.TrimSpace(undecided) || rows[0].Total != 4 {
		t.Errorf("first account only = %s", got)
	}
	n, err := q.CountAccountFingerprints(ctx, sqlcgen.CountAccountFingerprintsParams{UserID: me, Crowd: 3})
	if err != nil || n.Recorded != 6 || n.TooCommon != 1 {
		t.Errorf("counts = %+v, %v", n, err)
	}
	// Past @few a device stops being strong, and an address moderate.
	rows, err := q.ListLinkedAccounts(ctx, sqlcgen.ListLinkedAccountsParams{UserID: me, Few: 1, Crowd: 3, MaxAccounts: 100})
	if err != nil || rows[0].Weight != 2 || rows[len(rows)-1].Weight != 1 || names[rows[2].ID] == "device" {
		t.Errorf("widely shared: %+v, %v", rows, err)
	}

	review := func(a, b uuid.UUID, verdict string) int64 {
		t.Helper()
		n, err := q.ReviewAccountLink(ctx, sqlcgen.ReviewAccountLinkParams{UserID: a, OtherID: b, Verdict: verdict, DecidedBy: mod})
		if err != nil {
			t.Fatalf("review: %v", err)
		}
		return n
	}
	// Decided from either side, it is one decision, shown on both.
	review(me, network, "dismissed")
	review(network, me, "confirmed")
	review(device, me, "dismissed")
	review(me, stranger, "confirmed") // nothing shared that counts
	if review(me, deleted, "confirmed") != 0 || review(me, me, "confirmed") != 0 {
		t.Error("reviewed a deleted account or an account against itself")
	}
	rows, got := list(me, false, 100)
	if got != "network:network*1/3=1 stranger:*0/0=0 address:address*1/3=2 banned:network*1/3=1 "+strings.TrimSpace(undecided) {
		t.Errorf("after reviews = %s", got)
	}
	if rows[0].Verdict == nil || *rows[0].Verdict != "confirmed" || rows[0].DecidedBy == nil || !rows[0].DecidedAt.Valid {
		t.Errorf("review = %+v", rows[0])
	}
	if rows, _ := list(network, false, 100); rows[0].ID != me || *rows[0].Verdict != "confirmed" {
		t.Errorf("the other side does not show the decision: %+v", rows[0])
	}
	if err := q.ClearAccountLinkReview(ctx, sqlcgen.ClearAccountLinkReviewParams{UserID: stranger, OtherID: me}); err != nil {
		t.Fatal(err)
	}
	if _, got := list(me, false, 100); strings.Contains(got, "stranger") {
		t.Errorf("withdrawn review still listed: %s", got)
	}

	count := func(id uuid.UUID) (n int) {
		t.Helper()
		if err := st.Pool.QueryRow(ctx, `SELECT count(*) FROM account_link_reviews WHERE user_low = $1 OR user_high = $1`, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	name := "deleted-" + uuid.NewString()[:8]
	if _, err := q.AnonymizeDeletedUser(ctx, sqlcgen.AnonymizeDeletedUserParams{ID: network, Username: name, Email: name + "@example.test"}); err != nil {
		t.Fatal(err)
	}
	if count(network) != 0 || count(device) != 1 {
		t.Errorf("after deletion: %d and %d reviews, want 0 and 1", count(network), count(device))
	}
	// A decision that raced a deletion is swept.
	exec(`UPDATE users SET deleted_at = now() WHERE id = $1`, device)
	if err := q.DeleteTracesOfDeletedAccounts(ctx); err != nil {
		t.Fatal(err)
	}
	if count(device) != 0 {
		t.Error("the sweep left a deleted account's review")
	}
}
