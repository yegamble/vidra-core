//go:build integration

package store

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// Whom automatic restrictions would affect, and that each rule keeps out those it
// is meant to. One rolled back snapshot: the totals are about the whole instance,
// and other tests share this database.
func TestPreviewRestrictions(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, err := New(ctx, dsn(t))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(st.Close)
	tx, err := st.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	q := sqlcgen.New(tx)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	names := map[uuid.UUID]string{}
	ids := map[string]uuid.UUID{}
	// An account opened this many days ago.
	seed := func(label string, days int) uuid.UUID {
		t.Helper()
		name := "rp-" + uuid.NewString()[:8]
		var id uuid.UUID
		if err := tx.QueryRow(ctx, `INSERT INTO users (username, email, password_hash, created_at)
			VALUES ($1, $2, '', now() - make_interval(days => $3)) RETURNING id`, name, name+"@example.test", days).Scan(&id); err != nil {
			t.Fatalf("seed: %v", err)
		}
		names[id], ids[label] = label, id
		return id
	}
	run := strings.ReplaceAll(uuid.NewString(), "-", "")
	saw := func(kind, thing string, days int, users ...uuid.UUID) {
		t.Helper()
		for _, id := range users {
			exec(`INSERT INTO account_fingerprints (user_id, kind, digest, first_seen_at) VALUES ($1, $2, $3, now() - make_interval(days => $4))`,
				id, kind, fmt.Sprintf("%-64s", run+thing), days)
		}
	}
	ban := func(id uuid.UUID, days int) {
		t.Helper()
		exec(`UPDATE users SET is_active = false WHERE id = $1`, id)
		exec(`INSERT INTO user_bans (user_id, reason, banned_at) VALUES ($1, 'r', now() - make_interval(days => $2))`, id, days)
	}
	suspend := func(id uuid.UUID, days, left int) {
		t.Helper()
		exec(`INSERT INTO account_sanctions (user_id, kind, reason, created_at, ends_at)
			VALUES ($1, 'suspension', 'r', now() - make_interval(days => $2), now() + make_interval(days => $3))`, id, days, left)
	}
	review := func(a, b uuid.UUID, verdict string) {
		t.Helper()
		if _, err := q.ReviewAccountLink(ctx, sqlcgen.ReviewAccountLinkParams{UserID: a, OtherID: b, Verdict: verdict, DecidedBy: a}); err != nil {
			t.Fatal(err)
		}
	}
	params := sqlcgen.PreviewRestrictionsParams{MaxAccounts: 100000, Crowd: 8, Few: 3, WindowDays: 90, GraceDays: 30, MinReporters: 2, MinDislikes: 2}
	look := func() ([]sqlcgen.PreviewRestrictionsRow, map[string]sqlcgen.PreviewRestrictionsRow) {
		t.Helper()
		rows, err := q.PreviewRestrictions(ctx, params)
		if err != nil || len(rows) == 0 {
			t.Fatalf("preview: %d rows, %v", len(rows), err)
		}
		mine := map[string]sqlcgen.PreviewRestrictionsRow{}
		for _, r := range rows {
			if l, ok := names[r.UserID.Bytes]; ok && r.UserID.Valid {
				mine[l] = r
			}
		}
		return rows, mine
	}
	before, _ := look()

	banned := seed("banned", 300)
	ban(banned, 10)
	// The same browser and connection, opened after the ban.
	back := seed("back", 5)
	saw("device", "d1", 5, banned, back)
	saw("network", "n1", 5, banned, back)
	// The same, but it was already there: a relative, as likely as not.
	relative := seed("relative", 200)
	saw("device", "d2", 5, banned, relative)
	saw("address", "a2", 5, banned, relative)
	// Opened after, but the browser is all there is.
	browser := seed("browser", 5)
	saw("device", "d3", 5, banned, browser)
	saw("address", "a4", 5, banned, seed("address", 5))
	saw("network", "n5", 5, banned, seed("neighbour", 5))
	// More than @few on one device or address.
	busy := []uuid.UUID{banned, seed("busy1", 5), seed("busy2", 5), seed("busy3", 5)}
	saw("device", "d6", 5, busy...)
	saw("network", "n6", 5, busy...)
	saw("address", "a7", 5, banned, seed("cafe1", 5), seed("cafe2", 5), seed("cafe3", 5))
	// A crowd on one connection says nothing, not even that there is a match.
	crowd := []uuid.UUID{banned}
	for i := range 9 {
		crowd = append(crowd, seed(fmt.Sprint("crowd", i), 5))
	}
	saw("address", "a8", 5, crowd...)

	// Forgiven: the ban, the account and the match are all over 30 days old.
	old := seed("oldban", 300)
	ban(old, 60)
	for i, label := range []string{"forgiven", "reported", "upheld"} {
		saw("device", fmt.Sprint("o", i), 50, old, seed(label, 200))
	}
	saw("device", "o3", 2, old, seed("lately", 200))
	// Suspended counts like banned; one that ended, or an account closed with no
	// ban on record, does not.
	suspended, over, closed, self := seed("suspended", 90), seed("over", 90), seed("closed", 90), seed("self", 90)
	suspend(suspended, 9, 9)
	suspend(over, 9, -1)
	exec(`UPDATE users SET is_active = false WHERE id IN ($1, $2)`, closed, self)
	saw("device", "s1", 5, suspended, seed("ofsuspended", 5))
	saw("network", "s1", 5, suspended, ids["ofsuspended"])
	for i, id := range []uuid.UUID{over, closed, self} {
		saw("device", fmt.Sprint("x", i), 5, id, seed(fmt.Sprint("ofnobody", i), 5))
	}
	// What staff decided goes before what was recorded, and one pair's dismissal
	// leaves another alone.
	cleared, twice, sure := seed("cleared", 5), seed("twice", 5), seed("sure", 200)
	saw("device", "r1", 5, banned, cleared)
	saw("network", "r1", 5, banned, cleared)
	review(banned, cleared, "dismissed")
	saw("device", "r2", 5, banned, twice)
	saw("network", "r2", 5, banned, twice)
	saw("network", "r3", 5, suspended, twice)
	saw("device", "r3", 5, suspended, twice)
	review(twice, banned, "dismissed")
	review(sure, banned, "confirmed")
	// Never someone already penalised, gone, or staff.
	for i, label := range []string{"alsobanned", "alsosuspended", "selfclosed", "deleted", "mod"} {
		id := seed(label, 5)
		saw("device", fmt.Sprint("z", i), 5, banned, id)
		saw("network", fmt.Sprint("z", i), 5, banned, id)
	}
	ban(ids["alsobanned"], 1)
	suspend(ids["alsosuspended"], 1, 5)
	exec(`UPDATE users SET is_active = false WHERE id = $1`, ids["selfclosed"])
	exec(`UPDATE users SET deleted_at = now(), is_active = false WHERE id = $1`, ids["deleted"])
	exec(`UPDATE users SET role = 'moderator' WHERE id = $1`, ids["mod"])
	// A banned member of staff is not named either.
	exstaff := seed("exstaff", 90)
	ban(exstaff, 9)
	exec(`UPDATE users SET role = 'moderator' WHERE id = $1`, exstaff)
	saw("device", "e1", 5, exstaff, seed("ofstaff", 5))
	// Staff beside them move nothing: d9 is on @few accounts only without the moderator.
	near := seed("nearstaff", 5)
	saw("device", "d9", 5, banned, near, seed("nearstaff2", 5), ids["mod"])
	saw("network", "d9", 5, banned, near)

	// Trouble: two reporters of one account's own video, two dislikes.
	reporter := func(target uuid.UUID, status string, days int) {
		exec(`INSERT INTO reports (reporter_id, target_type, reported_user_id, reason, status, created_at, resolved_at)
			VALUES ($1, 'account', $2, 'r', $3, now() - make_interval(days => $4), CASE WHEN $3 <> 'open' THEN now() - make_interval(days => $4) END)`,
			seed(uuid.NewString(), 5), target, status, days)
	}
	video := func(owner uuid.UUID) (id uuid.UUID) {
		t.Helper()
		if err := tx.QueryRow(ctx, `WITH c AS (INSERT INTO channels (owner_id, handle, display_name) VALUES ($1, $2, 'c') RETURNING id)
			INSERT INTO videos (channel_id, title) SELECT id, 'v' FROM c RETURNING id`, owner, "rp"+uuid.NewString()[:8]).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	rate := func(v uuid.UUID, rating string, by ...uuid.UUID) {
		for _, id := range by {
			exec(`INSERT INTO video_ratings (video_id, user_id, rating) VALUES ($1, $2, $3)`, v, id, rating)
		}
	}
	reporter(ids["reported"], "open", 3)
	exec(`INSERT INTO reports (reporter_id, target_type, video_id, reason) VALUES ($1, 'video', $2, 'r')`, relative, video(ids["reported"]))
	reporter(ids["upheld"], "accepted", 5)
	weak := func(label string) uuid.UUID {
		id := seed(label, 5)
		saw("network", "w"+label, 5, banned, id)
		return id
	}
	disliked, mixed, warned, withdrawn, rejected, stale := weak("disliked"), weak("mixed"), weak("warned"), weak("withdrawn"), weak("rejected"), weak("stale")
	rate(video(disliked), "dislike", relative, browser, disliked)
	v := video(mixed)
	rate(v, "dislike", relative, browser)
	rate(v, "like", near, back)
	exec(`INSERT INTO account_sanctions (user_id, kind, reason) VALUES ($1, 'warning', 'r')`, warned)
	exec(`INSERT INTO account_sanctions (user_id, kind, reason, lifted_at, lifted_by) VALUES ($1, 'warning', 'r', now(), $2)`, withdrawn, ids["mod"])
	reporter(rejected, "rejected", 3)
	reporter(rejected, "open", 3)
	reporter(stale, "open", 100)
	reporter(stale, "open", 3)

	rows, mine := look()
	want := map[string]string{
		"back": "very_strong", "ofsuspended": "very_strong", "twice": "very_strong", "sure": "very_strong", "nearstaff": "very_strong",
		"relative": "moderate", "browser": "moderate", "address": "moderate", "lately": "moderate", "upheld": "moderate",
		"busy1": "moderate", "busy2": "moderate", "busy3": "moderate", "nearstaff2": "moderate",
		"reported": "weak", "disliked": "weak", "warned": "weak",
	}
	for l, r := range mine {
		if want[l] != r.Outcome {
			t.Errorf("%s = %q, want %q: %+v", l, r.Outcome, want[l], r)
		}
	}
	for l := range want {
		if _, ok := mine[l]; !ok {
			t.Errorf("%s is missing", l)
		}
	}
	// Counted without being listed: forgiven; and the neighbour, three in the
	// cafe, and four weak ones without enough trouble.
	a, b := before[0], rows[0]
	for name, got := range map[string][2]int64{
		"held": {b.Held - a.Held, 5}, "comparable": {b.Comparable - a.Comparable, 5},
		"very strong": {b.VeryStrong - a.VeryStrong, 5}, "moderate": {b.Moderate - a.Moderate, 9}, "weak": {b.Weak - a.Weak, 3},
		"lapsed": {b.Lapsed - a.Lapsed, 1}, "waiting": {b.Waiting - a.Waiting, 8},
	} {
		if got[0] != got[1] {
			t.Errorf("%s = %d, want %d", name, got[0], got[1])
		}
	}
	if r := mine["back"]; r.HeldID.Bytes != banned || !r.HeldBanned || !r.OpenedAfter || !r.Device || r.Address || !r.Network || r.Confirmed || r.Matches != 1 {
		t.Errorf("back = %+v", r)
	}
	if r := mine["twice"]; r.HeldID.Bytes != suspended || r.HeldBanned || r.Matches != 1 {
		t.Errorf("a dismissed match is still named: %+v", r)
	}
	if r := mine["sure"]; !r.Confirmed || r.Device || r.OpenedAfter {
		t.Errorf("sure = %+v", r)
	}
	if mine["reported"].Reporters != 2 || mine["disliked"].Dislikes != 2 || !mine["warned"].WarnedAt.Valid {
		t.Errorf("trouble = %+v %+v %+v", mine["reported"], mine["disliked"], mine["warned"])
	}
	// The match began 2 days ago, so 28 remain; an upheld report starts it again.
	for l, days := range map[string]int{"lately": 28, "upheld": 25} {
		if left := time.Until(mine[l].LapsesAt.Time); left > time.Duration(days)*24*time.Hour || left < time.Duration(days)*24*time.Hour-time.Hour {
			t.Errorf("%s lapses in %s, want %d days", l, left, days)
		}
	}
	for i := 1; i < len(rows); i++ {
		if order := "very_strong moderate weak"; strings.Index(order, rows[i-1].Outcome) > strings.Index(order, rows[i].Outcome) {
			t.Fatalf("row %d: %s after %s", i, rows[i].Outcome, rows[i-1].Outcome)
		}
	}
	params.MaxAccounts = 1
	if rows, _ := look(); len(rows) != 1 || rows[0].Outcome != "very_strong" || rows[0].Moderate != b.Moderate {
		t.Errorf("limited = %+v", rows)
	}
	params.MaxAccounts = 0
	if rows, _ := look(); len(rows) != 1 || rows[0].UserID.Valid || rows[0].Held != b.Held {
		t.Errorf("totals only = %+v", rows)
	}
}
