//go:build integration

package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// candidate reports whether the ledger's video is an enrolment candidate under
// a hold-back of k days, a one-hour failed-row retry delay and a one-day delay
// for the "permanent" code. The query is global, so the answer is filtered to
// this test's video; the limit is far above any shared-database backlog.
//
// It also asks ReferenceEnrolmentGate, which repeats the candidates gate
// without the ledger anti-join: while the video has no live or failed ledger
// row the two must agree, so every gate test here also proves the enroller's
// last look against the same fixture.
func (l *refLedger) candidate(k int64) bool {
	l.t.Helper()
	rows, err := l.q.ListReferenceEnrolmentCandidates(l.ctx, sqlcgen.ListReferenceEnrolmentCandidatesParams{
		HoldbackDays: k, RetryFailedAfterSeconds: 3600, PermanentCodes: []string{"permanent"},
		RetryPermanentAfterSeconds: 86400, SelfWithdrawnCodes: []string{"self"}, Lim: 100000})
	if err != nil {
		l.t.Fatalf("list candidates: %v", err)
	}
	found := false
	for _, r := range rows {
		if r.VideoID == l.videoID {
			if r.MasterKey != l.masterKey {
				l.t.Fatalf("candidate master_key = %q, want %q", r.MasterKey, l.masterKey)
			}
			found = true
		}
	}
	gate, err := l.q.ReferenceEnrolmentGate(l.ctx, sqlcgen.ReferenceEnrolmentGateParams{
		VideoID: l.videoID, MasterKey: l.masterKey, HoldbackDays: k})
	if err != nil {
		l.t.Fatalf("enrolment gate: %v", err)
	}
	var rows64 int64
	if err := l.st.Pool.QueryRow(l.ctx, `SELECT count(*) FROM ipfs_reference_pins
		WHERE video_id = $1 AND (state <> 'withdrawn' OR last_error_code = 'self')`, l.videoID).Scan(&rows64); err != nil {
		l.t.Fatal(err)
	}
	if (found && !gate) || (rows64 == 0 && found != gate) {
		l.t.Fatalf("candidates query says %v, ReferenceEnrolmentGate says %v", found, gate)
	}
	return found
}

// publicFor moves the video's hold-back clock to `age` ago. Only the 0201
// trigger writes video_public_since in the product; the fixture backdates it.
func (l *refLedger) publicFor(age time.Duration) {
	l.t.Helper()
	l.exec(`UPDATE video_public_since SET public_since = now() - make_interval(secs => $2) WHERE video_id = $1`,
		l.videoID, age.Seconds())
	if l.publicSince() == nil {
		l.t.Fatal("fixture: the video has no clock to backdate")
	}
}

func (l *refLedger) publicSince() *time.Time {
	l.t.Helper()
	var at time.Time
	err := l.st.Pool.QueryRow(l.ctx, `SELECT public_since FROM video_public_since WHERE video_id = $1`, l.videoID).Scan(&at)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		l.t.Fatal(err)
	}
	return &at
}

const day = 24 * time.Hour

// TestReferenceCandidatesHoldBack: owner ruling 2026-12-05 "Hold-back, no
// opt-out" with the clock ruled "Since public": a video is a candidate only
// once it has been public and published for K days.
func TestReferenceCandidatesHoldBack(t *testing.T) {
	l := newRefLedger(t)
	if l.publicSince() == nil {
		t.Fatal("a video inserted public and published has no public_since")
	}
	if l.candidate(7) {
		t.Fatal("a video public for seconds is a candidate at K=7")
	}
	if !l.candidate(0) {
		t.Fatal("K=0 must mean no wait")
	}
	if !l.candidate(-3) {
		t.Fatal("a negative K read from settings must mean no wait, not an error or never")
	}
	l.publicFor(6*day + 23*time.Hour)
	if l.candidate(7) {
		t.Fatal("public for K-1 days (and change) is a candidate at K=7")
	}
	l.publicFor(8 * day)
	if !l.candidate(7) {
		t.Fatal("public for K+1 days is not a candidate at K=7")
	}
	// A forced K far above the registry's 365 holds back; it never errors.
	if l.candidate(1 << 40) {
		t.Fatal("an absurd K admitted a video")
	}
}

// TestReferenceCandidatesClockRestarts: "going private and back restarts it".
func TestReferenceCandidatesClockRestarts(t *testing.T) {
	l := newRefLedger(t)
	l.publicFor(30 * day)
	if !l.candidate(7) {
		t.Fatal("fixture: a video public for 30 days is not a candidate")
	}
	l.exec(`UPDATE videos SET privacy = 'private' WHERE id = $1`, l.videoID)
	if l.publicSince() != nil {
		t.Fatal("public_since survives going private")
	}
	if l.candidate(0) {
		t.Fatal("a private video is a candidate")
	}
	l.exec(`UPDATE videos SET privacy = 'public' WHERE id = $1`, l.videoID)
	if got := l.publicSince(); got == nil || time.Since(*got) > time.Minute {
		t.Fatalf("private -> public did not restart the clock: %v", got)
	}
	if l.candidate(7) {
		t.Fatal("private -> public kept the old clock")
	}
	// Leaving 'published' (a re-transcode hold) is the same: the video stops
	// being public AND published, so the clock restarts when it returns.
	l.publicFor(30 * day)
	l.exec(`UPDATE videos SET state = 'transcoding' WHERE id = $1`, l.videoID)
	l.exec(`UPDATE videos SET state = 'published' WHERE id = $1`, l.videoID)
	if l.candidate(7) {
		t.Fatal("published -> transcoding -> published kept the old clock")
	}
	// An unrelated update keeps the clock.
	l.publicFor(30 * day)
	l.exec(`UPDATE videos SET title = 'renamed', privacy = 'public' WHERE id = $1`, l.videoID)
	if !l.candidate(7) {
		t.Fatal("an update that leaves the video public restarted the clock")
	}
}

// TestReferenceCandidatesOpenReport: an OPEN report against the video holds it
// back; a resolved one does not. Only reports whose video_id is this video
// count (the narrowest reading; account/comment reports are an open question).
func TestReferenceCandidatesOpenReport(t *testing.T) {
	l := newRefLedger(t)
	l.publicFor(30 * day)
	reporter, _ := seedOwnerChannel(l.ctx, t, l.st, "ipfsrep")
	var report uuid.UUID
	if err := l.st.Pool.QueryRow(l.ctx, `INSERT INTO reports (reporter_id, target_type, video_id, reason)
		VALUES ($1, 'video', $2, 'test') RETURNING id`, reporter, l.videoID).Scan(&report); err != nil {
		t.Fatal(err)
	}
	if l.candidate(0) {
		t.Fatal("a video with an open report is a candidate")
	}
	for _, status := range []string{"rejected", "accepted"} {
		l.exec(`UPDATE reports SET status = $2 WHERE id = $1`, report, status)
		if !l.candidate(7) {
			t.Fatalf("a %s report still holds the video back", status)
		}
	}
	// A remote (federated Flag) report has no local reporter but the same video_id.
	l.exec(`INSERT INTO reports (target_type, video_id, reason, remote_reporter_actor_url,
		remote_reporter_domain, remote_flag_activity_id)
		VALUES ('video', $1, 'test', 'https://example.com/actor', 'example.com', 'https://example.com/flag/1')`, l.videoID)
	if l.candidate(0) {
		t.Fatal("an open remote report does not hold the video back")
	}
}

// TestReferenceCandidatesLedger: a (video, generation) with a live, recently
// failed or withdrawing ledger row is not offered again; a withdrawn one is,
// and so is a failed one once the retry delay has passed, but still only
// through the hold-back and report gate.
func TestReferenceCandidatesLedger(t *testing.T) {
	l := newRefLedger(t)
	l.publicFor(30 * day)
	pin, err := l.insert(l.masterKey, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if l.candidate(7) {
		t.Fatal("an enrolling video is a candidate")
	}
	if l.root(pin.ID, "bafyfixture") != 1 || l.pinned(pin.ID, "bafyfixture") != 1 {
		t.Fatal("fixture: the pin did not reach pinned")
	}
	if l.candidate(7) {
		t.Fatal("a pinned video is a candidate")
	}
	if l.set(pin.ID, "pinned", "withdrawing") != 1 {
		t.Fatal("fixture: pinned -> withdrawing did not move")
	}
	if l.candidate(7) {
		t.Fatal("a withdrawing video is a candidate")
	}
	if l.set(pin.ID, "withdrawing", "withdrawn") != 1 {
		t.Fatal("fixture: withdrawing -> withdrawn did not move")
	}
	if !l.candidate(7) {
		t.Fatal("a withdrawn video that is still eligible is not a candidate")
	}
	failed, err := l.insert(l.masterKey, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if l.set(failed.ID, "enrolling", "failed") != 1 {
		t.Fatal("fixture: enrolling -> failed did not move")
	}
	if l.candidate(7) {
		t.Fatal("a failed enrolment is offered again before the retry delay")
	}
	l.exec(`UPDATE ipfs_reference_pins SET updated_at = now() - interval '2 hours' WHERE id = $1`, failed.ID)
	if !l.candidate(7) {
		t.Fatal("a failed enrolment past the retry delay is not offered again")
	}
	reporter, _ := seedOwnerChannel(l.ctx, t, l.st, "ipfsretry")
	l.exec(`INSERT INTO reports (reporter_id, target_type, video_id, reason) VALUES ($1, 'video', $2, 'test')`,
		reporter, l.videoID)
	if l.candidate(7) {
		t.Fatal("a failed enrolment with an open report is retried")
	}
	l.exec(`DELETE FROM reports WHERE video_id = $1`, l.videoID)
	l.publicFor(day)
	if l.candidate(7) {
		t.Fatal("a failed enrolment is retried inside the hold-back")
	}
	l.publicFor(30 * day)
	// A refusal that cannot heal until the video changes waits the longer delay.
	l.exec(`UPDATE ipfs_reference_pins SET last_error_code = 'permanent', updated_at = now() - interval '2 hours' WHERE id = $1`, failed.ID)
	if l.candidate(7) {
		t.Fatal("a permanently refused enrolment is retried after the short delay")
	}
	l.exec(`UPDATE ipfs_reference_pins SET updated_at = now() - interval '2 days' WHERE id = $1`, failed.ID)
	if !l.candidate(7) {
		t.Fatal("a permanently refused enrolment is never retried")
	}
}

// TestReferenceCandidatesStayInsideTheView: every exclusion the 0194 view makes
// still excludes, even at K=0 and with no report.
func TestReferenceCandidatesStayInsideTheView(t *testing.T) {
	l := newRefLedger(t)
	l.publicFor(30 * day)
	if !l.candidate(0) {
		t.Fatal("fixture: the eligible video is not a candidate")
	}
	var owner uuid.UUID
	if err := l.st.Pool.QueryRow(l.ctx, `SELECT c.owner_id FROM videos v JOIN channels c ON c.id = v.channel_id
		WHERE v.id = $1`, l.videoID).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, change string
		subject      uuid.UUID
	}{
		{"private", "UPDATE videos SET privacy='private' WHERE id=$1", l.videoID},
		{"unlisted", "UPDATE videos SET privacy='unlisted' WHERE id=$1", l.videoID},
		{"internal", "UPDATE videos SET privacy='internal' WHERE id=$1", l.videoID},
		{"draft", "UPDATE videos SET state='draft' WHERE id=$1", l.videoID},
		{"sensitive", "UPDATE videos SET is_sensitive=true WHERE id=$1", l.videoID},
		{"sensitive flags alone", "UPDATE videos SET sensitive_flags=ARRAY['violent'] WHERE id=$1", l.videoID},
		{"inactive owner", "UPDATE users SET is_active=false WHERE id=$1", owner},
		{"deleted owner", "UPDATE users SET deleted_at=now() WHERE id=$1", owner},
		{"unlisted owner", "UPDATE users SET unlisted=true WHERE id=$1", owner},
		{"banned owner", "INSERT INTO user_bans(user_id,reason) VALUES($1,'test')", owner},
		{"blocked video", "INSERT INTO video_blocks(video_id) VALUES($1)", l.videoID},
		{"password present", "INSERT INTO video_passwords(video_id,password_hash) VALUES($1,'fixture')", l.videoID},
		{"DRM key present", "INSERT INTO video_drm_keys(video_id,key_id,content_key_sealed) VALUES($1,uuid_generate_v4(),'fixture')", l.videoID},
		{"playlist pending", "UPDATE streaming_playlists SET state='pending' WHERE video_id=$1", l.videoID},
		{"deleted playlist", "DELETE FROM streaming_playlists WHERE video_id=$1", l.videoID},
		{"new transcode queued", "UPDATE videos SET transcode_generation=2 WHERE id=$1", l.videoID},
		{"unversioned transcode", "UPDATE videos SET transcode_generation=0 WHERE id=$1", l.videoID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx, err := l.st.Pool.Begin(l.ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(context.Background()) }()
			if _, err := tx.Exec(l.ctx, tc.change, tc.subject); err != nil {
				t.Fatal(err)
			}
			rows, err := l.q.WithTx(tx).ListReferenceEnrolmentCandidates(l.ctx,
				sqlcgen.ListReferenceEnrolmentCandidatesParams{HoldbackDays: 0, Lim: 100000})
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range rows {
				if r.VideoID == l.videoID {
					t.Fatalf("%s: still a candidate", tc.name)
				}
			}
		})
	}
}

// TestMigration0201BackfillCountsAsWaited: ruling "Since public, existing
// count now" — videos already public when 0201 first runs are treated as
// having waited; everything else starts with no clock. A down/up cycle counts
// as a first deploy only while the ledger is empty; once enrolment has ever
// run, the re-up restarts every clock instead of skipping the hold-back.
func TestMigration0201BackfillCountsAsWaited(t *testing.T) {
	base := dsn(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	rnd := make([]byte, 6)
	_, _ = rand.Read(rnd)
	tempDB := "vidra_migtest_holdback_" + hex.EncodeToString(rnd)
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	if _, err := admin.Exec(ctx, `CREATE DATABASE `+pgx.Identifier{tempDB}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = admin.Exec(context.Background(), `DROP DATABASE IF EXISTS `+pgx.Identifier{tempDB}.Sanitize()+` WITH (FORCE)`)
	}()
	u, _ := url.Parse(base)
	u.Path = "/" + tempDB
	conn, err := pgx.Connect(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	var up0201 upMigration
	for _, m := range loadUpMigrations(t) {
		if m.version < 201 {
			applyMigration(ctx, t, conn, m)
		}
		if m.version == 201 {
			up0201 = m
		}
	}
	if up0201.path == "" {
		t.Fatal("migration 0201 not found")
	}
	var channel uuid.UUID
	if err := conn.QueryRow(ctx, `WITH u AS (INSERT INTO users (username, email, password_hash)
		VALUES ('mig201u', 'mig201u@example.test', 'x') RETURNING id)
		INSERT INTO channels (owner_id, handle, display_name) SELECT id, 'mig201c', 'T' FROM u RETURNING id`).Scan(&channel); err != nil {
		t.Fatal(err)
	}
	seed := func(privacy, state string) uuid.UUID {
		var id uuid.UUID
		if err := conn.QueryRow(ctx, `INSERT INTO videos (channel_id, title, privacy, state, transcode_generation)
			VALUES ($1, 'm', $2, $3, 1) RETURNING id`, channel, privacy, state).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Exec(ctx, `INSERT INTO streaming_playlists (video_id, master_key, state, format)
			VALUES ($1, $2, 'ready', 'cmaf')`, id, "streaming-playlists/"+id.String()+"/r1/master.m3u8"); err != nil {
			t.Fatal(err)
		}
		return id
	}
	public, private, draft := seed("public", "published"), seed("private", "published"), seed("public", "draft")
	applyMigration(ctx, t, conn, up0201)

	q := sqlcgen.New(conn)
	epoch := time.Unix(0, 0)
	// clock returns a video's public_since, or nil when it has no row.
	clock := func(id uuid.UUID) *time.Time {
		t.Helper()
		var at time.Time
		err := conn.QueryRow(ctx, `SELECT public_since FROM video_public_since WHERE video_id = $1`, id).Scan(&at)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			t.Fatal(err)
		}
		return &at
	}
	isEpoch := func(at *time.Time) bool { return at != nil && at.Equal(epoch) }
	isRecent := func(at *time.Time) bool {
		return at != nil && time.Since(*at) < time.Minute && time.Since(*at) > -time.Minute
	}

	if got := clock(public); !isEpoch(got) {
		t.Fatalf("first 0201 with an empty ledger: already-public clock = %v, want the epoch", got)
	}
	rows, err := q.ListReferenceEnrolmentCandidates(ctx, sqlcgen.ListReferenceEnrolmentCandidatesParams{HoldbackDays: 365, Lim: 100})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].VideoID != public {
		t.Fatalf("candidates at K=365 right after 0201 = %+v, want only the already-public video %s", rows, public)
	}
	for _, id := range []uuid.UUID{private, draft} {
		if got := clock(id); got != nil {
			t.Fatalf("a video not public at 0201 has a clock: %v", got)
		}
	}
	// Published after the migration: it waits like any other.
	if _, err := conn.Exec(ctx, `UPDATE videos SET privacy = 'public' WHERE id = $1`, private); err != nil {
		t.Fatal(err)
	}
	if got := clock(private); !isRecent(got) {
		t.Fatalf("made public after 0201: clock = %v, want now", got)
	}
	if rows, err = q.ListReferenceEnrolmentCandidates(ctx, sqlcgen.ListReferenceEnrolmentCandidatesParams{HoldbackDays: 7, Lim: 100}); err != nil || len(rows) != 1 {
		t.Fatalf("a video made public after 0201 skipped the hold-back: rows=%+v err=%v", rows, err)
	}

	down, err := os.ReadFile(filepath.Join("..", "..", "migrations", "0201_video_public_since.down.sql"))
	if err != nil {
		t.Fatal(err)
	}
	cycle := func() {
		t.Helper()
		if _, err := conn.Exec(ctx, string(down)); err != nil {
			t.Fatalf("0201 down: %v", err)
		}
		if _, err := conn.Exec(ctx, `UPDATE videos SET title = 'between' WHERE id = $1`, draft); err != nil {
			t.Fatalf("videos writable after 0201 down: %v", err)
		}
		applyMigration(ctx, t, conn, up0201)
	}

	// Down and re-up with an EMPTY ledger: enrolment never ran, so this is
	// still a first deploy and both public videos count as having waited.
	cycle()
	for _, id := range []uuid.UUID{public, private} {
		if got := clock(id); !isEpoch(got) {
			t.Fatalf("re-up with an empty ledger: clock(%s) = %v, want the epoch", id, got)
		}
	}
	if got := clock(draft); got != nil {
		t.Fatalf("re-up gave a draft a clock: %v", got)
	}

	// Down and re-up once the ledger has ever held a row: the re-up must hold
	// back (clocks restart now), never skip the hold-back. A plain INSERT, not
	// InsertReferencePin: that write is fenced by 0206, which this schema stops
	// short of.
	if _, err := conn.Exec(ctx, `INSERT INTO ipfs_reference_pins (video_id, master_key, chunker, chunk_size,
		cid_version, raw_leaves, wrap_with_directory) VALUES ($1, $2, 'size-1048576', 1048576, 1, true, true)`,
		public, "streaming-playlists/"+public.String()+"/r1/master.m3u8"); err != nil {
		t.Fatal(err)
	}
	cycle()
	for _, id := range []uuid.UUID{public, private} {
		if got := clock(id); !isRecent(got) {
			t.Fatalf("re-up after enrolment ran: clock(%s) = %v, want now", id, got)
		}
	}
	if rows, err = q.ListReferenceEnrolmentCandidates(ctx, sqlcgen.ListReferenceEnrolmentCandidatesParams{HoldbackDays: 1, Lim: 100}); err != nil || len(rows) != 0 {
		t.Fatalf("re-up after enrolment ran offered candidates at K=1: rows=%+v err=%v", rows, err)
	}
}

// TestReferenceCandidatesUntriedBeforeRetried: a failed row past its retry
// delay is offered after a never-attempted candidate even when its clock is
// older, so a failure that keeps re-reading a large tree cannot spend the
// day's budget ahead of videos not yet tried.
func TestReferenceCandidatesUntriedBeforeRetried(t *testing.T) {
	retried, fresh := newRefLedger(t), newRefLedger(t)
	retried.publicFor(60 * day)
	fresh.publicFor(30 * day)
	pin, err := retried.insert(retried.masterKey, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if retried.set(pin.ID, "enrolling", "failed") != 1 {
		t.Fatal("fixture: enrolling -> failed did not move")
	}
	retried.exec(`UPDATE ipfs_reference_pins SET updated_at = now() - interval '2 hours' WHERE id = $1`, pin.ID)
	rows, err := retried.q.ListReferenceEnrolmentCandidates(retried.ctx, sqlcgen.ListReferenceEnrolmentCandidatesParams{
		HoldbackDays: 7, RetryFailedAfterSeconds: 3600, RetryPermanentAfterSeconds: 86400,
		SelfWithdrawnCodes: []string{"self"}, Lim: 100000})
	if err != nil {
		t.Fatal(err)
	}
	at := map[uuid.UUID]int{}
	for i, r := range rows {
		at[r.VideoID] = i + 1
	}
	if at[retried.videoID] == 0 || at[fresh.videoID] == 0 {
		t.Fatalf("both must be candidates: positions %v", at)
	}
	if at[fresh.videoID] > at[retried.videoID] {
		t.Fatalf("the retried failure (older clock) is offered before the untried video: %d < %d",
			at[retried.videoID], at[fresh.videoID])
	}
}

// TestReferenceCandidatesSelfWithdrawnWaitsLikeAFailure: a row the enroller
// withdrew for a cause of its own (a failed pin, an interrupted pass, a heal)
// waits the failed-row retry delay and sorts with the retried rows; a row
// withdrawn because the video left the view and came back is offered at once,
// with the untried ones.
func TestReferenceCandidatesSelfWithdrawnWaitsLikeAFailure(t *testing.T) {
	self, left, fresh := newRefLedger(t), newRefLedger(t), newRefLedger(t)
	for _, l := range []*refLedger{self, left, fresh} {
		l.publicFor(30 * day)
	}
	self.publicFor(60 * day) // the oldest clock: only the retried sort keeps it last
	for l, code := range map[*refLedger]string{self: "self", left: "left_gate"} {
		pin, err := l.insert(l.masterKey, 1<<20)
		if err != nil || l.root(pin.ID, "bafyfixture") != 1 || l.pinned(pin.ID, "bafyfixture") != 1 ||
			l.set(pin.ID, "pinned", "withdrawing") != 1 || l.set(pin.ID, "withdrawing", "withdrawn") != 1 {
			t.Fatalf("fixture: %v", err)
		}
		l.exec(`UPDATE ipfs_reference_pins SET last_error_code = $2 WHERE id = $1`, pin.ID, code)
	}
	if self.candidate(7) || !left.candidate(7) {
		t.Fatal("a self-withdrawn row was offered inside the retry delay, or a left-the-view row was held back")
	}
	self.exec(`UPDATE ipfs_reference_pins SET updated_at = now() - interval '2 hours' WHERE video_id = $1`, self.videoID)
	rows, err := self.q.ListReferenceEnrolmentCandidates(self.ctx, sqlcgen.ListReferenceEnrolmentCandidatesParams{
		HoldbackDays: 7, RetryFailedAfterSeconds: 3600, RetryPermanentAfterSeconds: 86400,
		SelfWithdrawnCodes: []string{"self"}, Lim: 100000})
	if err != nil {
		t.Fatal(err)
	}
	at := map[uuid.UUID]int{}
	for i, r := range rows {
		at[r.VideoID] = i + 1
	}
	if at[self.videoID] == 0 || at[left.videoID] == 0 || at[fresh.videoID] == 0 ||
		at[self.videoID] < at[fresh.videoID] || at[self.videoID] < at[left.videoID] {
		t.Fatalf("positions self %d, left %d, fresh %d; the self-withdrawn row must come after both",
			at[self.videoID], at[left.videoID], at[fresh.videoID])
	}
}
