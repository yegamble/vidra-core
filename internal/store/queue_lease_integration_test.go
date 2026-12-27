//go:build integration

// Integration test: the durable queues' claim semantics against a REAL
// PostgreSQL with migrations applied.
//
// The property under test is the one that makes running more than one
// vidra-core instance safe: TWO CONCURRENT CLAIMERS MUST NEVER RECEIVE THE SAME
// ROW. Before the lease retrofit, federation delivery, ATProto cross-post and
// the search outbox were plain SELECTs — nothing marked a row as taken, so two
// nodes would both read it and both act on it. For federation and ATProto that
// is externally visible (a duplicate activity delivered to every remote server;
// a second Bluesky post on a user's public feed) and a retry cannot undo it.
//
// A fake repository cannot prove this: the guarantee comes from
// FOR UPDATE SKIP LOCKED inside one statement, which is a database behaviour.
//
// Run via `make test-integration`:
//
//	docker compose --profile core up -d postgres redis migrate
//	DATABASE_URL=postgres://vidra:vidra@localhost:5432/vidra?sslmode=disable \
//	go test -tags=integration -race ./internal/store/...
package store

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
	"github.com/vidra/vidra-core/internal/store/storetest"
)

// leaseStore opens the shared integration database.
func leaseStore(t *testing.T) *Store {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	st, err := New(ctx, dsn(t))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(st.Close)
	return st
}

// privateDeliveryQueue is leaseStore on a federation_deliveries of its own
// (storetest.PrivateDeliveryQueue), where the rows a test seeds are the only
// due ones its claims can see.
func privateDeliveryQueue(t *testing.T) *Store {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	st, err := New(ctx, storetest.PrivateDeliveryQueue(t, dsn(t)))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(st.Close)
	return st
}

// claimRace runs two claims concurrently and reports the IDs each returned. The
// claims run on SEPARATE connections, because two claims on one connection are
// serialised by the connection itself and would pass regardless.
func claimRace[T comparable](t *testing.T, claim func(context.Context) ([]T, error)) (a, b []T) {
	t.Helper()
	ctx := context.Background()
	var wg sync.WaitGroup
	var errA, errB error
	wg.Add(2)
	go func() { defer wg.Done(); a, errA = claim(ctx) }()
	go func() { defer wg.Done(); b, errB = claim(ctx) }()
	wg.Wait()
	if errA != nil || errB != nil {
		t.Fatalf("concurrent claims errored: %v / %v", errA, errB)
	}
	return a, b
}

// assertDisjoint fails when the same id was handed to both claimers.
func assertDisjoint[T comparable](t *testing.T, queue string, a, b []T) {
	t.Helper()
	seen := make(map[T]bool, len(a))
	for _, id := range a {
		seen[id] = true
	}
	for _, id := range b {
		if seen[id] {
			t.Fatalf("%s: id %v was claimed by BOTH workers — two instances would each act on it", queue, id)
		}
	}
	if len(a)+len(b) == 0 {
		t.Fatalf("%s: neither claimer got anything; the test proved nothing", queue)
	}
}

// TestFederationDeliveryClaimIsExclusive is the sharpest of the three: a
// duplicate delivery is visible to every remote server that receives it.
func TestFederationDeliveryClaimIsExclusive(t *testing.T) {
	st := privateDeliveryQueue(t)
	q := st.Queries()
	ctx := context.Background()

	const seeded = 6
	enqueue := func() {
		t.Helper()
		for range seeded {
			if err := q.EnqueueDelivery(ctx, sqlcgen.EnqueueDeliveryParams{
				InboxUrl: "https://remote.example/inbox",
				Payload:  []byte(`{"type":"Create"}`),
			}); err != nil {
				t.Fatalf("EnqueueDelivery: %v", err)
			}
		}
	}
	claim := func(ctx context.Context) ([]uuid.UUID, error) {
		rows, err := q.ClaimDueDeliveries(ctx, sqlcgen.ClaimDueDeliveriesParams{
			BatchSize: 10, LeaseSeconds: 300,
		})
		if err != nil {
			return nil, err
		}
		ids := make([]uuid.UUID, 0, len(rows))
		for _, r := range rows {
			ids = append(ids, r.ID)
		}
		return ids, nil
	}

	// First with the overlap FORCED. Two goroutines often finish one after the
	// other, and then the second sees the first's committed lease and takes
	// nothing whether or not the claim locks anything: with FOR UPDATE SKIP
	// LOCKED deleted from the query, the race further down still passed about
	// half its runs. So one claimer is held open mid-transaction, on its own
	// connection, and a second claims against it on a deadline: a claim that
	// does not skip locked rows waits for the first to end, and it fires.
	enqueue()
	holder, err := st.Pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire holder connection: %v", err)
	}
	defer holder.Release()
	tx, err := holder.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	const heldBatch = 3
	heldRows, err := q.WithTx(tx).ClaimDueDeliveries(ctx, sqlcgen.ClaimDueDeliveriesParams{
		BatchSize: heldBatch, LeaseSeconds: 300,
	})
	if err != nil {
		t.Fatalf("held claim: %v", err)
	}
	held := make([]uuid.UUID, 0, len(heldRows))
	for _, r := range heldRows {
		held = append(held, r.ID)
	}
	if len(held) != heldBatch {
		t.Fatalf("held claim got %d deliveries, want %d", len(held), heldBatch)
	}
	overlapCtx, cancelOverlap := context.WithTimeout(ctx, 5*time.Second)
	rest, err := claim(overlapCtx)
	cancelOverlap()
	if err != nil {
		t.Fatalf("a claim overlapping another did not step over the rows it holds — it waited for them and "+
			"hit its deadline (this is what a claim without FOR UPDATE SKIP LOCKED does; released, it would "+
			"go on to deliver the same activities a second time): %v", err)
	}
	assertDisjoint(t, "federation_deliveries (overlapping)", held, rest)
	if len(rest) != seeded-heldBatch {
		t.Fatalf("the overlapping claim was handed %d deliveries, want the %d the first claimer left",
			len(rest), seeded-heldBatch)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit held claim: %v", err)
	}

	// Then unforced, as two workers would meet: a second batch, two claims fired
	// together. The first batch is leased by now, so these are the only due rows
	// and the count is exact — one neither claimer got is a delivery nobody sends.
	enqueue()
	a, b := claimRace(t, claim)
	assertDisjoint(t, "federation_deliveries", a, b)
	if got := len(a) + len(b); got != seeded {
		t.Errorf("the two claimers were handed %d deliveries between them, want all %d", got, seeded)
	}

	// And the lease actually holds: an immediate further claim sees nothing,
	// because every row's next_attempt_at was pushed forward.
	again, err := claim(ctx)
	if err != nil {
		t.Fatalf("claim after leasing: %v", err)
	}
	if len(again) != 0 {
		t.Errorf("a claim immediately after leasing returned %d rows; the lease is not holding", len(again))
	}
}

// TestATProtoPostClaimIsExclusive: a duplicate here is a second post on the
// user's public Bluesky feed.
func TestATProtoPostClaimIsExclusive(t *testing.T) {
	st := leaseStore(t)
	q := st.Queries()
	ctx := context.Background()

	// Each post row needs a real video, which needs a channel and a user.
	_, channelID, cleanup := seedUserAndChannel(t, st)
	t.Cleanup(cleanup)
	wanted := map[uuid.UUID]bool{}
	for i := range 6 {
		var videoID uuid.UUID
		if err := st.Pool.QueryRow(ctx,
			`INSERT INTO videos (channel_id, title, privacy, state) VALUES ($1, $2, 'public', 'published') RETURNING id`,
			channelID, "lease-race",
		).Scan(&videoID); err != nil {
			t.Fatalf("seed video %d: %v", i, err)
		}
		if err := q.EnqueueATProtoPost(ctx, videoID); err != nil {
			t.Fatalf("EnqueueATProtoPost: %v", err)
		}
		wanted[videoID] = true
	}

	claim := func(ctx context.Context) ([]uuid.UUID, error) {
		rows, err := q.ClaimDueATProtoPosts(ctx, sqlcgen.ClaimDueATProtoPostsParams{
			BatchSize: 10, LeaseSeconds: 300,
		})
		if err != nil {
			return nil, err
		}
		ids := make([]uuid.UUID, 0, len(rows))
		for _, r := range rows {
			if wanted[r.VideoID] {
				ids = append(ids, r.ID)
			}
		}
		return ids, nil
	}
	a, b := claimRace(t, claim)
	assertDisjoint(t, "atproto_posts", a, b)
}

// TestSearchOutboxClaimIsExclusive: the least harmful of the three (the search
// service dedupes on event_id) but still double the requests for no benefit.
func TestSearchOutboxClaimIsExclusive(t *testing.T) {
	st := leaseStore(t)
	q := st.Queries()
	ctx := context.Background()

	// The claim is head-of-line (0197): a pending row another test left leased
	// or backing off would hold back every row below, and the race would prove
	// nothing. Start from an empty pending queue.
	if _, err := st.Pool.Exec(ctx, `DELETE FROM search_outbox WHERE state = 'pending'`); err != nil {
		t.Fatalf("clear pending outbox: %v", err)
	}
	marker := uuid.NewString()
	for range 6 {
		if err := q.EnqueueSearchEvent(ctx, sqlcgen.EnqueueSearchEventParams{
			EventType: "lease-race-" + marker,
			Payload:   []byte(`{}`),
		}); err != nil {
			t.Fatalf("EnqueueSearchEvent: %v", err)
		}
	}
	t.Cleanup(func() {
		_, _ = st.Pool.Exec(ctx, `DELETE FROM search_outbox WHERE event_type = $1`, "lease-race-"+marker)
	})

	claim := func(ctx context.Context) ([]int64, error) {
		rows, err := q.ClaimDueSearchEvents(ctx, sqlcgen.ClaimDueSearchEventsParams{
			BatchSize: 20, LeaseSeconds: 300,
		})
		if err != nil {
			return nil, err
		}
		ids := make([]int64, 0, len(rows))
		for _, r := range rows {
			if r.EventType == "lease-race-"+marker {
				ids = append(ids, r.ID)
			}
		}
		return ids, nil
	}
	a, b := claimRace(t, claim)
	assertDisjoint(t, "search_outbox", a, b)
}

// TestExpiredLeaseBecomesClaimableAgain is the recovery half of the contract.
// The lease IS the crash recovery: a worker that dies mid-job leaves a row whose
// next_attempt_at eventually elapses, and it becomes due again on its own. No
// boot-time sweep, and no assumption about which other instances are alive.
func TestExpiredLeaseBecomesClaimableAgain(t *testing.T) {
	st := privateDeliveryQueue(t)
	q := st.Queries()
	ctx := context.Background()

	if err := q.EnqueueDelivery(ctx, sqlcgen.EnqueueDeliveryParams{
		InboxUrl: "https://remote.example/inbox",
		Payload:  []byte(`{"type":"Create"}`),
	}); err != nil {
		t.Fatalf("EnqueueDelivery: %v", err)
	}

	// A one-second lease stands in for a worker that claimed and then died.
	rows, err := q.ClaimDueDeliveries(ctx, sqlcgen.ClaimDueDeliveriesParams{BatchSize: 10, LeaseSeconds: 1})
	if err != nil {
		t.Fatalf("first claim: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("first claim got %d rows, want the one delivery", len(rows))
	}
	// Immediately: still leased.
	rows, err = q.ClaimDueDeliveries(ctx, sqlcgen.ClaimDueDeliveriesParams{BatchSize: 10, LeaseSeconds: 300})
	if err != nil {
		t.Fatalf("second claim: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("the row was re-claimed while its lease was live")
	}
	// After the lease elapses: due again, with no sweeper involved.
	time.Sleep(1200 * time.Millisecond)
	rows, err = q.ClaimDueDeliveries(ctx, sqlcgen.ClaimDueDeliveriesParams{BatchSize: 10, LeaseSeconds: 300})
	if err != nil {
		t.Fatalf("third claim: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("the row did not become claimable after its lease expired; a crashed worker would strand it")
	}
}

// assertClaimIDsAscending fails when ids are not in ascending byte order. That
// is the order PostgreSQL sorts the uuid type in, so it is the order a claim
// whose rows all tie on created_at must return them in.
func assertClaimIDsAscending(t *testing.T, queue string, ids []uuid.UUID) {
	t.Helper()
	for i := 1; i < len(ids); i++ {
		if bytes.Compare(ids[i][:], ids[i-1][:]) < 0 {
			t.Errorf("%s: claim is not ordered by (created_at, id) — %s came back before %s",
				queue, ids[i-1], ids[i])
		}
	}
}

// assertTiedCreatedAt fails when the seeded rows did NOT end up sharing one
// created_at. Without the tie the ordering test proves nothing: created_at
// alone already orders rows that have distinct created_at values.
func assertTiedCreatedAt(t *testing.T, st *Store, query string, arg any) {
	t.Helper()
	var distinct int
	if err := st.Pool.QueryRow(context.Background(), query, arg).Scan(&distinct); err != nil {
		t.Fatalf("count distinct created_at: %v", err)
	}
	if distinct != 1 {
		t.Fatalf("seeded rows have %d distinct created_at values, want 1; the tie the test needs did not happen", distinct)
	}
}

// TestClaimReturnOrderIsATotalOrder covers the OTHER half of the claim
// contract: not just WHICH rows a claimer gets, but the order it gets them in.
//
// federation_deliveries and atproto_posts sorted the claim by created_at alone.
// created_at defaults to now(), and now() is TRANSACTION-fixed: every row a
// fan-out enqueues inside one transaction carries a byte-identical created_at,
// so ORDER BY created_at leaves them tied and PostgreSQL may emit tied rows in
// any order it likes — a different one on each claim. Both consumers apply what
// they are handed last-write-wins (a Delete overtaking its Update leaves the
// remote server showing a deleted object; the reverse resurrects it), so the
// return order IS the behaviour, and it has to be deterministic.
//
// The tiebreak is id, and it has to BE the tiebreak rather than the whole sort:
// unlike search_outbox's BIGSERIAL id, these two tables' ids are random
// uuid_generate_v4() values, so ORDER BY id alone would be a total order over
// an order that means nothing.
//
// A fake repository cannot prove this: which order a sort emits tied rows in is
// a database behaviour.
func TestClaimReturnOrderIsATotalOrder(t *testing.T) {
	st := leaseStore(t)
	q := st.Queries()
	ctx := context.Background()

	const seeded = 8

	// --- federation_deliveries, on a queue of its own: the seeded rows, no others.
	dst := privateDeliveryQueue(t)
	tx, err := dst.Pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	for range seeded {
		if _, err := tx.Exec(ctx,
			`INSERT INTO federation_deliveries (inbox_url, payload) VALUES ($1, $2)`,
			"https://remote.example/inbox", []byte(`{"type":"Create"}`),
		); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("enqueue delivery in tx: %v", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit deliveries: %v", err)
	}
	assertTiedCreatedAt(t, dst,
		`SELECT count(DISTINCT created_at) FROM federation_deliveries WHERE payload = $1`, []byte(`{"type":"Create"}`))

	rows, err := dst.Queries().ClaimDueDeliveries(ctx, sqlcgen.ClaimDueDeliveriesParams{BatchSize: 500, LeaseSeconds: 300})
	if err != nil {
		t.Fatalf("ClaimDueDeliveries: %v", err)
	}
	deliveryIDs := make([]uuid.UUID, 0, seeded)
	for _, r := range rows {
		deliveryIDs = append(deliveryIDs, r.ID)
	}
	if len(deliveryIDs) != seeded {
		t.Fatalf("claimed %d deliveries, want the %d seeded", len(deliveryIDs), seeded)
	}
	assertClaimIDsAscending(t, "federation_deliveries", deliveryIDs)

	// --- atproto_posts: same tie, same tiebreak. Each queued post needs a real
	// video (video_id is UNIQUE and FKs to videos).
	_, channelID, cleanup := seedUserAndChannel(t, st)
	t.Cleanup(cleanup)

	videoIDs := make([]uuid.UUID, 0, seeded)
	tx, err = st.Pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	for range seeded {
		var videoID uuid.UUID
		if err := tx.QueryRow(ctx,
			`INSERT INTO videos (channel_id, title, privacy, state) VALUES ($1, 'claim-order', 'public', 'published') RETURNING id`,
			channelID,
		).Scan(&videoID); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("seed video in tx: %v", err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO atproto_posts (video_id) VALUES ($1)`, videoID); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("enqueue post in tx: %v", err)
		}
		videoIDs = append(videoIDs, videoID)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit posts: %v", err)
	}
	assertTiedCreatedAt(t, st,
		`SELECT count(DISTINCT created_at) FROM atproto_posts WHERE video_id = ANY($1)`, videoIDs)

	mineVideo := make(map[uuid.UUID]bool, len(videoIDs))
	for _, id := range videoIDs {
		mineVideo[id] = true
	}
	posts, err := q.ClaimDueATProtoPosts(ctx, sqlcgen.ClaimDueATProtoPostsParams{BatchSize: 500, LeaseSeconds: 300})
	if err != nil {
		t.Fatalf("ClaimDueATProtoPosts: %v", err)
	}
	postIDs := make([]uuid.UUID, 0, seeded)
	for _, r := range posts {
		if mineVideo[r.VideoID] {
			postIDs = append(postIDs, r.ID)
		}
	}
	if len(postIDs) < 2 {
		t.Fatalf("claimed %d of our %d posts; too few to prove an ordering", len(postIDs), seeded)
	}
	if len(postIDs) < seeded {
		t.Logf("claimed %d of %d posts (a concurrent claimer took the rest)", len(postIDs), seeded)
	}
	assertClaimIDsAscending(t, "atproto_posts", postIDs)
}

// TestStateFlipClaimsAreExclusive covers the six queues that claim by flipping a
// row to 'running' rather than by leasing. Those were `UPDATE ... WHERE id IN
// (SELECT ... LIMIT n)` with no row locking — the classic queue anti-pattern,
// where the ids are chosen before any lock is taken so two concurrent claimers
// can select the same row. FOR UPDATE SKIP LOCKED is what makes them safe.
//
// transcode_jobs stands in for the set: they are the same statement shape, and
// this one is the most expensive to get wrong (two workers encoding the same
// video into the same output prefix, corrupting each other's tree).
func TestStateFlipClaimsAreExclusive(t *testing.T) {
	st := leaseStore(t)
	q := st.Queries()
	ctx := context.Background()

	_, channelID, cleanup := seedUserAndChannel(t, st)
	t.Cleanup(cleanup)

	wanted := map[uuid.UUID]bool{}
	for i := range 6 {
		var videoID uuid.UUID
		if err := st.Pool.QueryRow(ctx,
			`INSERT INTO videos (channel_id, title, privacy, state) VALUES ($1, 'claim-race', 'public', 'published') RETURNING id`,
			channelID,
		).Scan(&videoID); err != nil {
			t.Fatalf("seed video %d: %v", i, err)
		}
		if err := q.EnqueueTranscodeJob(ctx, sqlcgen.EnqueueTranscodeJobParams{
			VideoID:       videoID,
			SourceKey:     "web-videos/" + videoID.String() + ".mp4",
			TranscodeType: "all",
		}); err != nil {
			t.Fatalf("EnqueueTranscodeJob: %v", err)
		}
		wanted[videoID] = true
	}

	claim := func(ctx context.Context) ([]uuid.UUID, error) {
		rows, err := q.ClaimDueTranscodeJobs(ctx, 10)
		if err != nil {
			return nil, err
		}
		ids := make([]uuid.UUID, 0, len(rows))
		for _, r := range rows {
			if wanted[r.VideoID] {
				ids = append(ids, r.ID)
			}
		}
		return ids, nil
	}
	a, b := claimRace(t, claim)
	assertDisjoint(t, "transcode_jobs", a, b)

	// Every one of our jobs must now be 'running' exactly once — no row left
	// pending because two claimers fought over it, and none claimed twice.
	var running int
	if err := st.Pool.QueryRow(ctx,
		`SELECT count(*) FROM transcode_jobs j JOIN videos v ON v.id = j.video_id
		 WHERE v.channel_id = $1 AND j.state = 'running'`, channelID).Scan(&running); err != nil {
		t.Fatalf("count running: %v", err)
	}
	if running != len(wanted) {
		t.Errorf("%d jobs are running, want all %d claimed exactly once", running, len(wanted))
	}
}

// TestLeaseRenewAndSweepCycle is the crash-recovery contract that replaced the
// boot-time blanket requeue.
//
// The old shape requeued EVERY row in 'running' at start-up, which was safe only
// while the process doing it was the deployment's only worker. A second instance
// booting would have requeued jobs the first was actively running. The lease
// makes the distinction real:
//
//   - a worker that keeps renewing keeps its job (nobody may take it);
//   - a worker that stops renewing loses it to the sweep (anybody may take it).
//
// Both halves are asserted, because only having the second is how you build a
// recovery mechanism that steals live work.
func TestLeaseRenewAndSweepCycle(t *testing.T) {
	st := leaseStore(t)
	q := st.Queries()
	ctx := context.Background()

	_, channelID, cleanup := seedUserAndChannel(t, st)
	t.Cleanup(cleanup)

	var videoID uuid.UUID
	if err := st.Pool.QueryRow(ctx,
		`INSERT INTO videos (channel_id, title, privacy, state) VALUES ($1, 'lease-cycle', 'public', 'published') RETURNING id`,
		channelID,
	).Scan(&videoID); err != nil {
		t.Fatalf("seed video: %v", err)
	}
	if err := q.EnqueueTranscodeJob(ctx, sqlcgen.EnqueueTranscodeJobParams{
		VideoID: videoID, SourceKey: "web-videos/x.mp4", TranscodeType: "all",
	}); err != nil {
		t.Fatalf("EnqueueTranscodeJob: %v", err)
	}

	rows, err := q.ClaimDueTranscodeJobs(ctx, 50)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	var jobID uuid.UUID
	for _, r := range rows {
		if r.VideoID == videoID {
			jobID = r.ID
		}
	}
	if jobID == uuid.Nil {
		t.Fatal("our job was not claimed")
	}

	state := func() (string, time.Time) {
		t.Helper()
		var s string
		var next time.Time
		if err := st.Pool.QueryRow(ctx,
			`SELECT state, next_attempt_at FROM transcode_jobs WHERE id = $1`, jobID).Scan(&s, &next); err != nil {
			t.Fatalf("read job: %v", err)
		}
		return s, next
	}

	// The claim must have taken a lease: a running row is not due.
	gotState, leaseUntil := state()
	if gotState != "running" {
		t.Fatalf("state after claim = %q, want running", gotState)
	}
	if !leaseUntil.After(time.Now()) {
		t.Fatal("claim did not push next_attempt_at forward; the row is immediately sweepable")
	}

	// A live worker's job survives a sweep.
	if _, err := q.SweepExpiredTranscodeJobs(ctx); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if gotState, _ = state(); gotState != "running" {
		t.Fatalf("the sweep requeued a job whose lease is still live (state=%q) — "+
			"that is exactly the multi-node bug the lease exists to prevent", gotState)
	}

	// Renewal pushes the lease further out.
	if err := q.RenewTranscodeJobLease(ctx, jobID); err != nil {
		t.Fatalf("renew: %v", err)
	}
	_, renewed := state()
	if !renewed.After(leaseUntil) {
		t.Errorf("renew did not extend the lease (%v -> %v)", leaseUntil, renewed)
	}

	// Simulate the worker dying: expire the lease by hand, then sweep.
	if _, err := st.Pool.Exec(ctx,
		`UPDATE transcode_jobs SET next_attempt_at = now() - interval '1 second' WHERE id = $1`, jobID); err != nil {
		t.Fatalf("expire lease: %v", err)
	}
	n, err := q.SweepExpiredTranscodeJobs(ctx)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if n < 1 {
		t.Fatal("the sweep returned nothing for an expired lease; a crashed worker would strand the job forever")
	}
	if gotState, _ = state(); gotState != "pending" {
		t.Errorf("state after sweep = %q, want pending", gotState)
	}

	// And the attempt counter advanced, so a job that kills its worker every time
	// dead-letters through the normal path instead of looping forever.
	var attempts int32
	if err := st.Pool.QueryRow(ctx, `SELECT attempts FROM transcode_jobs WHERE id = $1`, jobID).Scan(&attempts); err != nil {
		t.Fatalf("read attempts: %v", err)
	}
	if attempts < 1 {
		t.Errorf("attempts = %d after a sweep, want >= 1 so a poisonous job cannot loop forever", attempts)
	}
}

// TestRenewCannotReviveAFinishedJob guards the state predicate on the renew
// query. Without it a late heartbeat from a worker that has already completed
// (or dead-lettered) its job would push a terminal row's due time around.
func TestRenewCannotReviveAFinishedJob(t *testing.T) {
	st := leaseStore(t)
	q := st.Queries()
	ctx := context.Background()

	_, channelID, cleanup := seedUserAndChannel(t, st)
	t.Cleanup(cleanup)

	var videoID uuid.UUID
	if err := st.Pool.QueryRow(ctx,
		`INSERT INTO videos (channel_id, title, privacy, state) VALUES ($1, 'lease-revive', 'public', 'published') RETURNING id`,
		channelID,
	).Scan(&videoID); err != nil {
		t.Fatalf("seed video: %v", err)
	}
	if err := q.EnqueueTranscodeJob(ctx, sqlcgen.EnqueueTranscodeJobParams{
		VideoID: videoID, SourceKey: "web-videos/y.mp4", TranscodeType: "all",
	}); err != nil {
		t.Fatalf("EnqueueTranscodeJob: %v", err)
	}
	rows, err := q.ClaimDueTranscodeJobs(ctx, 50)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	var jobID uuid.UUID
	for _, r := range rows {
		if r.VideoID == videoID {
			jobID = r.ID
		}
	}
	if jobID == uuid.Nil {
		t.Fatal("our job was not claimed")
	}
	if err := q.CompleteTranscodeJob(ctx, jobID); err != nil {
		t.Fatalf("complete: %v", err)
	}

	var before time.Time
	if err := st.Pool.QueryRow(ctx, `SELECT next_attempt_at FROM transcode_jobs WHERE id = $1`, jobID).Scan(&before); err != nil {
		t.Fatalf("read: %v", err)
	}
	if err := q.RenewTranscodeJobLease(ctx, jobID); err != nil {
		t.Fatalf("renew: %v", err)
	}
	var after time.Time
	if err := st.Pool.QueryRow(ctx, `SELECT next_attempt_at FROM transcode_jobs WHERE id = $1`, jobID).Scan(&after); err != nil {
		t.Fatalf("read: %v", err)
	}
	if !after.Equal(before) {
		t.Errorf("renew moved a completed job's lease (%v -> %v); it must only touch running rows", before, after)
	}
}

// TestImportRunLeaseRenewAndSweepCycle is TestLeaseRenewAndSweepCycle for the
// PeerTube import queue, which had the SQL for a lease it never renewed. The
// property it pins is the first half of that pair: a run whose lease is live
// survives the sweep, so a migration that runs for hours is not handed back to
// the queue — and, on a second instance, to a second executor — while it is
// still writing.
func TestImportRunLeaseRenewAndSweepCycle(t *testing.T) {
	st := leaseStore(t)
	q := st.Queries()
	ctx := context.Background()

	var runID uuid.UUID
	if err := st.Pool.QueryRow(ctx,
		`INSERT INTO peertube_import_runs (mode, conflict_policy) VALUES ('run', 'skip') RETURNING id`,
	).Scan(&runID); err != nil {
		t.Fatalf("seed import run: %v", err)
	}
	// The single-active partial index allows one pending/running row at a time,
	// so this row must not outlive the test.
	t.Cleanup(func() {
		_, _ = st.Pool.Exec(context.Background(), `DELETE FROM peertube_import_runs WHERE id = $1`, runID)
	})

	claimed, err := q.ClaimDueImportRuns(ctx, 10)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	var found bool
	for _, r := range claimed {
		if r.ID == runID {
			found = true
		}
	}
	if !found {
		t.Fatal("our run was not claimed")
	}

	state := func() (string, time.Time) {
		t.Helper()
		var s string
		var next time.Time
		if err := st.Pool.QueryRow(ctx,
			`SELECT state, next_attempt_at FROM peertube_import_runs WHERE id = $1`, runID).Scan(&s, &next); err != nil {
			t.Fatalf("read run: %v", err)
		}
		return s, next
	}

	gotState, leaseUntil := state()
	if gotState != "running" {
		t.Fatalf("state after claim = %q, want running", gotState)
	}

	// A live worker's run survives the sweep jobrecovery runs every 2 minutes.
	if _, err := q.SweepExpiredImportRuns(ctx); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if gotState, _ = state(); gotState != "running" {
		t.Fatalf("the sweep requeued a run whose lease is still live (state=%q); a second "+
			"instance could then claim it and execute the same import concurrently", gotState)
	}

	// Renewal — the call the service now makes on a ticker — pushes the lease out.
	if err := q.RenewImportRunLease(ctx, runID); err != nil {
		t.Fatalf("renew: %v", err)
	}
	if _, renewed := state(); !renewed.After(leaseUntil) {
		t.Errorf("renew did not extend the lease (%v -> %v)", leaseUntil, renewed)
	}

	// And a lease that really has elapsed still comes back, so a crashed worker
	// does not strand the run forever.
	if _, err := st.Pool.Exec(ctx,
		`UPDATE peertube_import_runs SET next_attempt_at = now() - interval '1 second' WHERE id = $1`, runID); err != nil {
		t.Fatalf("expire lease: %v", err)
	}
	if _, err := q.SweepExpiredImportRuns(ctx); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if gotState, _ = state(); gotState != "pending" {
		t.Errorf("state after sweeping an expired lease = %q, want pending", gotState)
	}
}

// seedExpiredRunningTranscodeJob leaves one transcode job in the state a dead
// worker leaves behind: 'running' with a lease that has already elapsed. Each
// call seeds its own video, because transcode_jobs_active_video_idx allows only
// one live job per video.
func seedExpiredRunningTranscodeJob(t *testing.T, st *Store, channelID uuid.UUID) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	var videoID uuid.UUID
	if err := st.Pool.QueryRow(ctx,
		`INSERT INTO videos (channel_id, title, privacy, state)
		 VALUES ($1, 'sweep-race', 'public', 'published') RETURNING id`,
		channelID,
	).Scan(&videoID); err != nil {
		t.Fatalf("seed video: %v", err)
	}
	var jobID uuid.UUID
	if err := st.Pool.QueryRow(ctx,
		`INSERT INTO transcode_jobs (video_id, source_key, state, next_attempt_at)
		 VALUES ($1, 'web-videos/x.mp4', 'running', now() - interval '1 minute') RETURNING id`,
		videoID,
	).Scan(&jobID); err != nil {
		t.Fatalf("seed transcode job: %v", err)
	}
	return jobID
}

// TestSweepSkipsRowsAnotherSweeperHolds proves the property that makes the lease
// sweep safe to run on a worker FLEET rather than merely correct on one node:
// SweepExpired* takes its rows with FOR UPDATE SKIP LOCKED, so a sweeper that
// meets a row another transaction is already holding steps over it instead of
// queueing behind it.
//
// The distinguishing evidence is TIME, not row counts. A bare
// `UPDATE ... WHERE state = 'running' AND next_attempt_at <= now()` returns the
// same rows in the end — it just blocks on the held row until the other
// transaction ends first. So the test holds a lock and gives the sweep a
// deadline: with SKIP LOCKED it finishes immediately having done the rest of the
// work; without it, it waits for the lock and the deadline fires.
//
// A fake repository cannot prove any of this: it is a database behaviour.
func TestSweepSkipsRowsAnotherSweeperHolds(t *testing.T) {
	st := leaseStore(t)
	q := st.Queries()
	ctx := context.Background()

	_, channelID, cleanup := seedUserAndChannel(t, st)
	t.Cleanup(cleanup)

	held := seedExpiredRunningTranscodeJob(t, st, channelID)
	free := seedExpiredRunningTranscodeJob(t, st, channelID)

	// A second sweeper, mid-statement, holding one of the two rows. Its own
	// connection: a lock taken on the pool connection the sweep then uses would
	// be re-entrant and prove nothing.
	blocker, err := st.Pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire blocker connection: %v", err)
	}
	defer blocker.Release()
	tx, err := blocker.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	var locked uuid.UUID
	if err := tx.QueryRow(ctx,
		`SELECT id FROM transcode_jobs WHERE id = $1 FOR UPDATE`, held).Scan(&locked); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("lock row: %v", err)
	}

	sweepCtx, cancelSweep := context.WithTimeout(ctx, 5*time.Second)
	n, sweepErr := q.SweepExpiredTranscodeJobs(sweepCtx)
	cancelSweep()
	if sweepErr != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("the sweep did not step over a locked row — it waited for the lock and hit its deadline "+
			"(this is what a sweep without FOR UPDATE SKIP LOCKED does, and it is how N sweepers serialise): %v", sweepErr)
	}
	if n < 1 {
		_ = tx.Rollback(ctx)
		t.Fatalf("sweep requeued %d rows while one of two was locked, want at least the unlocked one", n)
	}

	var freeState string
	if err := st.Pool.QueryRow(ctx, `SELECT state FROM transcode_jobs WHERE id = $1`, free).Scan(&freeState); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("read unlocked job: %v", err)
	}
	if freeState != "pending" {
		_ = tx.Rollback(ctx)
		t.Fatalf("unlocked job state = %q, want pending: skipping a locked row must not cost the rows around it", freeState)
	}
	var heldState string
	if err := st.Pool.QueryRow(ctx, `SELECT state FROM transcode_jobs WHERE id = $1`, held).Scan(&heldState); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("read held job: %v", err)
	}
	if heldState != "running" {
		_ = tx.Rollback(ctx)
		t.Fatalf("held job state = %q, want running: a row another sweeper holds must be left alone this pass", heldState)
	}

	// Released, the skipped row is swept on the next pass — skipping defers work,
	// it never drops it.
	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if _, err := q.SweepExpiredTranscodeJobs(ctx); err != nil {
		t.Fatalf("second sweep: %v", err)
	}
	if err := st.Pool.QueryRow(ctx, `SELECT state FROM transcode_jobs WHERE id = $1`, held).Scan(&heldState); err != nil {
		t.Fatalf("read held job: %v", err)
	}
	if heldState != "pending" {
		t.Errorf("held job state after release = %q, want pending: a skipped row must come back on a later tick", heldState)
	}
}

// TestLeaseRenewalClearsTheStaleRunningGauge proves the operational projection
// can tell a live job from an abandoned one.
//
// OperationalJobQueueMetrics counts a claimed run as `stale_running` when its
// job_runs.updated_at is older than the staleness window (lease_expires_at, its
// other input, is populated by nothing). job_runs.updated_at comes from the
// source row's updated_at via the 0083 trigger — so while lease renewal touched
// only next_attempt_at, EVERY honestly healthy job that outlived the window was
// reported as stale, which for transcodes is most of them. A gauge that fires on
// every healthy job is not a gauge.
func TestLeaseRenewalClearsTheStaleRunningGauge(t *testing.T) {
	st := leaseStore(t)
	q := st.Queries()
	ctx := context.Background()

	_, channelID, cleanup := seedUserAndChannel(t, st)
	t.Cleanup(cleanup)

	jobID := seedExpiredRunningTranscodeJob(t, st, channelID)
	// A job that has been encoding for an hour: still running, still leased, and
	// last written to long before the staleness window.
	if _, err := st.Pool.Exec(ctx,
		`UPDATE transcode_jobs SET next_attempt_at = now() + interval '30 minutes',
		        updated_at = now() - interval '1 hour'
		 WHERE id = $1`, jobID); err != nil {
		t.Fatalf("age the job: %v", err)
	}

	const staleSeconds = 300
	stale := func() int64 {
		t.Helper()
		rows, err := q.OperationalJobQueueMetrics(ctx, staleSeconds)
		if err != nil {
			t.Fatalf("metrics: %v", err)
		}
		for _, r := range rows {
			if r.Queue == "transcode_jobs" {
				return r.StaleRunning
			}
		}
		return 0
	}

	before := stale()
	if before < 1 {
		t.Fatalf("stale_running = %d for a job untouched for an hour; the fixture no longer reproduces the gauge", before)
	}

	if err := q.RenewTranscodeJobLease(ctx, jobID); err != nil {
		t.Fatalf("renew: %v", err)
	}

	if after := stale(); after >= before {
		t.Errorf("stale_running = %d after a lease renewal, was %d: renewing IS the worker saying it is alive, "+
			"and the projection must hear it (the renew query has to bump updated_at, which the 0083 trigger "+
			"copies onto job_runs.updated_at)", after, before)
	}
}
