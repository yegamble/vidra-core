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
	// The moderator on the same device is neither listed nor counted.
	const undecided = "device:device*1/2=3 device:address*2/2=3 "
	const rest = "address:address*1/3=2 banned:network*1/3=1 network:network*1/3=1"
	if _, got := list(me, false, 100); got != undecided+rest {
		t.Errorf("a moderator's list = %s", got)
	}
	if rows, got := list(me, true, 100); !strings.Contains(got, "mod:device*1/3=3") || !strings.Contains(got, "device:device*1/3=3") || rows[0].Total != 5 {
		t.Errorf("an admin's list = %s", got)
	}
	if rows, got := list(me, false, 1); got != strings.TrimSpace(undecided) || rows[0].Total != 4 {
		t.Errorf("first account only = %s", got)
	}
	n, err := q.CountAccountFingerprints(ctx, sqlcgen.CountAccountFingerprintsParams{UserID: me, Crowd: 3})
	if err != nil || n.Recorded != 6 || n.TooCommon != 1 {
		t.Errorf("counts = %+v, %v", n, err)
	}
	// Staff must not move any number a moderator sees, even past the crowd limit:
	// three ordinary accounts and a moderator, with @crowd 3.
	odd := []uuid.UUID{seed("odd1", "user"), seed("odd2", "user"), seed("odd3", "user")}
	saw("device", "odd", append(odd, mod)...)
	saw("address", "odd", append(odd, mod)...)
	if _, got := list(odd[0], false, 100); strings.Count(got, "device*1/3=3") != 2 || strings.Count(got, "address*1/3=3") != 2 {
		t.Errorf("a moderator can tell staff are there: %s", got)
	}
	for staff, want := range map[bool]int64{false: 0, true: 1} {
		n, err := q.CountAccountFingerprints(ctx, sqlcgen.CountAccountFingerprintsParams{UserID: odd[0], Crowd: 3, IncludeStaff: staff})
		if err != nil || n.TooCommon != want {
			t.Errorf("too common, staff %v = %+v, want %d, %v", staff, n, want, err)
		}
	}
	// Past @few a device stops being strong, and an address moderate.
	rows, err := q.ListLinkedAccounts(ctx, sqlcgen.ListLinkedAccountsParams{UserID: me, Few: 1, Crowd: 3, MaxAccounts: 100})
	if err != nil || rows[0].Weight != 2 || rows[len(rows)-1].Weight != 1 || names[rows[2].ID] == "device" {
		t.Errorf("widely shared: %+v, %v", rows, err)
	}

	// A crowd on one device is reported, and the count stops at one past it.
	farm := make([]uuid.UUID, 5)
	for i := range farm {
		farm[i] = seed(fmt.Sprint("farm", i), "user")
	}
	saw("device", "farm", farm...)
	if rows, got := list(farm[0], false, 100); len(rows) != 4 || !strings.Contains(got, "farm1:device*1/4=2") {
		t.Errorf("a crowd on one device = %s", got)
	}
	if n, err := q.CountAccountFingerprints(ctx, sqlcgen.CountAccountFingerprintsParams{UserID: farm[0], Crowd: 3}); err != nil || n.TooCommon != 0 {
		t.Errorf("device counted as too common: %+v, %v", n, err)
	}

	// The owner marker hides an account from moderators whatever its role. Rolled
	// back: there is one owner, and other tests share this database.
	tx, err := st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, sql := range []string{`UPDATE users SET is_owner = false WHERE is_owner AND id <> $1`, `UPDATE users SET is_owner = true WHERE id = $1`} {
		if _, err := tx.Exec(ctx, sql, farm[1]); err != nil {
			t.Fatal(err)
		}
	}
	owned, err := q.WithTx(tx).ListLinkedAccounts(ctx, sqlcgen.ListLinkedAccountsParams{UserID: farm[0], Few: 3, Crowd: 9, MaxAccounts: 100})
	if err != nil || len(owned) != 3 || owned[0].Total != 3 {
		t.Errorf("with an owner among them: %+v, %v", owned, err)
	}
	for _, r := range owned {
		// Five accounts on the device, four without the owner.
		if r.ID == farm[1] || r.Accounts != 4 {
			t.Errorf("a moderator can tell the owner is there: %+v", r)
		}
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	// A ban and only the suspension in force are reported, without repeating the account.
	exec(`INSERT INTO user_bans (user_id, reason) VALUES ($1, 'r')`, farm[2])
	exec(`INSERT INTO account_sanctions (user_id, kind, reason, ends_at, lifted_at) VALUES
		($1, 'suspension', 'r', now() + interval '9 days', now()), ($1, 'suspension', 'r', now() + interval '1 day', NULL),
		($2, 'suspension', 'r', now() - interval '1 day', NULL)`, farm[3], farm[4])
	rows, got := list(farm[0], false, 100)
	if len(rows) != 4 || rows[0].Total != 4 {
		t.Fatalf("list = %s", got)
	}
	for _, r := range rows {
		until := time.Until(r.SuspendedUntil.Time)
		if r.BannedAt.Valid != (r.ID == farm[2]) || r.SuspendedUntil.Valid != (r.ID == farm[3]) || until > 48*time.Hour {
			t.Errorf("%s: banned %v, suspended %v", names[r.ID], r.BannedAt, r.SuspendedUntil)
		}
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
	rows, got = list(me, false, 100)
	if got != "network:network*1/3=1 stranger:*0/0=0 address:address*1/3=2 banned:network*1/3=1 "+strings.TrimSpace(undecided) {
		t.Errorf("after reviews = %s", got)
	}
	if rows[0].Verdict == nil || *rows[0].Verdict != "confirmed" || rows[0].DecidedBy == nil || !rows[0].DecidedAt.Valid {
		t.Errorf("review = %+v", rows[0])
	}
	if rows, _ := list(network, false, 100); rows[0].ID != me || *rows[0].Verdict != "confirmed" {
		t.Errorf("the other side does not show the decision: %+v", rows[0])
	}
	// A former staff member is no longer named.
	exec(`UPDATE users SET deleted_at = now() WHERE id = $1`, mod)
	if rows, _ := list(network, false, 100); rows[0].Verdict == nil || rows[0].DecidedBy != nil {
		t.Errorf("decided by a deleted account: %+v", rows[0])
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
