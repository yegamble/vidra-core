//go:build integration

package enroll

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math/rand/v2"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vidra/vidra-core/internal/leaderlock"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// shadowLedger runs the real generated queries against copies of the ledger
// tables (and the 0206 epoch row) in a schema of its own, first on the
// search_path: a bump committed here cannot fence another package's tests
// that share DATABASE_URL and write the public ledger at epoch 0.
func shadowLedger(t *testing.T) (*pgxpool.Pool, *sqlcgen.Queries) {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set; skipping integration test")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := "enroll_fence_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	stmts := []string{"CREATE SCHEMA " + schema}
	for _, tbl := range []string{"ipfs_reference_enroll_epoch", "ipfs_reference_pins", "ipfs_reference_objects", "ipfs_reference_budget_days"} {
		stmts = append(stmts, "CREATE TABLE "+schema+"."+tbl+" (LIKE public."+tbl+" INCLUDING ALL)")
	}
	stmts = append(stmts, "INSERT INTO "+schema+".ipfs_reference_enroll_epoch (id, epoch) VALUES (1, 0)")
	for _, s := range stmts {
		if _, err := admin.Exec(ctx, s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE") })
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ", public"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool, sqlcgen.New(pool)
}

// holder is a session holding an advisory lock in the enroller's lock class,
// under a key of its own, as an elector's session would; bump runs the real
// guarded bump on it.
type holder struct {
	c   *pgxpool.Conn
	key int32
}

func newHolder(t *testing.T, pool *pgxpool.Pool) *holder {
	t.Helper()
	ctx := context.Background()
	c, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	h := &holder{c: c, key: 1_000_000 + rand.Int32N(1_000_000_000)}
	if _, err := c.Exec(ctx, `SELECT pg_advisory_lock($1, $2)`, leaderlock.SingletonCronClass, h.key); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = c.Exec(context.Background(), `SELECT pg_advisory_unlock($1, $2)`, leaderlock.SingletonCronClass, h.key)
		c.Release()
	})
	return h
}

func (h *holder) params() sqlcgen.BumpReferenceEnrollEpochParams {
	return sqlcgen.BumpReferenceEnrollEpochParams{LockClass: leaderlock.SingletonCronClass, LockKey: h.key}
}

func (h *holder) bump(ctx context.Context) (int64, error) {
	return sqlcgen.New(h.c).BumpReferenceEnrollEpoch(ctx, h.params())
}

// Only a session holding the lock can bump: a holder whose lock is gone (its
// session died, or it unlocked) cannot bump late over its successor.
func TestOnlyTheLockSessionCanBump(t *testing.T) {
	pool, q := shadowLedger(t)
	ctx := context.Background()
	h := newHolder(t, pool)
	if _, err := q.BumpReferenceEnrollEpoch(ctx, h.params()); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("bump from a session without the lock: %v, want no row", err)
	}
	if e, err := h.bump(ctx); err != nil || e != 1 {
		t.Fatalf("bump on the lock session = %d, %v", e, err)
	}
	if _, err := h.c.Exec(ctx, `SELECT pg_advisory_unlock($1, $2)`, leaderlock.SingletonCronClass, h.key); err != nil {
		t.Fatal(err)
	}
	if _, err := h.bump(ctx); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("bump after unlocking: %v, want no row", err)
	}
	if held, err := q.ReferenceEnrollEpochHeld(ctx, 1); err != nil || !held {
		t.Fatalf("epoch moved by a refused bump (held(1) = %v, %v)", held, err)
	}
}

func seedPin(t *testing.T, q *sqlcgen.Queries, epoch int64) sqlcgen.InsertReferencePinRow {
	t.Helper()
	v := uuid.New()
	row, err := q.InsertReferencePin(context.Background(), sqlcgen.InsertReferencePinParams{VideoID: v,
		MasterKey: dir(v, 1) + "master.m3u8", Chunker: "size-1048576", ChunkSize: 1 << 20, CidVersion: 1,
		RawLeaves: true, WrapWithDirectory: true, Epoch: epoch})
	if err != nil {
		t.Fatal(err)
	}
	return row
}

func pinState(t *testing.T, pool *pgxpool.Pool, id int64) (state, code string) {
	t.Helper()
	if err := pool.QueryRow(context.Background(), `SELECT state, last_error_code FROM ipfs_reference_pins WHERE id = $1`,
		id).Scan(&state, &code); err != nil {
		t.Fatal(err)
	}
	return state, code
}

func toFailed(id, epoch int64) sqlcgen.SetReferencePinStateParams {
	return sqlcgen.SetReferencePinStateParams{ID: id, FromState: "enrolling", ToState: "failed", ErrorCode: CodeAddFailed, Epoch: epoch}
}

// A stale epoch changes no row in any fenced ledger write; the current one
// does. The budget charge is not fenced: read bytes are always counted.
func TestFencedWritesRefuseAStaleEpoch(t *testing.T) {
	pool, q := shadowLedger(t)
	ctx := context.Background()
	cur, err := newHolder(t, pool).bump(ctx)
	if err != nil || cur != 1 {
		t.Fatalf("bump = %d, %v", cur, err)
	}
	stale := cur - 1
	row := seedPin(t, q, cur)
	v := uuid.New()
	if _, err := q.InsertReferencePin(ctx, sqlcgen.InsertReferencePinParams{VideoID: v, MasterKey: "m", Chunker: "size-1",
		ChunkSize: 1, CidVersion: 1, Epoch: stale}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("stale insert pin: %v, want no row", err)
	}
	if n, err := q.InsertReferenceObject(ctx, sqlcgen.InsertReferenceObjectParams{Oid: "o", PinID: row.ID, RelPath: "a",
		ObjectKey: "k", Size: 1, Epoch: stale}); err != nil || n != 0 {
		t.Fatalf("stale insert object: rows %d, %v", n, err)
	}
	if n, err := q.RecordReferencePinRoot(ctx, sqlcgen.RecordReferencePinRootParams{ID: row.ID, RootCid: "bafy", Epoch: stale}); err != nil || n != 0 {
		t.Fatalf("stale record root: rows %d, %v", n, err)
	}
	if n, err := q.SetReferencePinState(ctx, toFailed(row.ID, stale)); err != nil || n != 0 {
		t.Fatalf("stale set state: rows %d, %v", n, err)
	}
	var pins, objects int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM ipfs_reference_pins), (SELECT count(*) FROM ipfs_reference_objects)`).Scan(&pins, &objects); err != nil {
		t.Fatal(err)
	}
	if state, _ := pinState(t, pool, row.ID); pins != 1 || objects != 0 || state != "enrolling" {
		t.Fatalf("pins %d objects %d state %s; a stale write must change nothing", pins, objects, state)
	}
	if held, err := q.ReferenceEnrollEpochHeld(ctx, stale); err != nil || held {
		t.Fatalf("stale epoch held = %v, %v", held, err)
	}
	if n, err := q.SetReferencePinState(ctx, toFailed(row.ID, cur)); err != nil || n != 1 {
		t.Fatalf("current set state: rows %d, %v", n, err)
	}
	if n, err := q.AddReferenceBudgetBytes(ctx, sqlcgen.AddReferenceBudgetBytesParams{Consumer: "enrolment", Bytes: 5}); err != nil || n != 5 {
		t.Fatalf("budget charge after a stale write = %d, %v; it is not fenced", n, err)
	}
}

// waitBlocked waits until the backend pid is waiting on a lock.
func waitBlocked(t *testing.T, pool *pgxpool.Pool, pid uint32) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		var wait *string
		if err := pool.QueryRow(context.Background(), `SELECT wait_event_type FROM pg_stat_activity WHERE pid = $1`,
			int32(pid)).Scan(&wait); err != nil {
			t.Fatal(err)
		}
		if wait != nil && *wait == "Lock" {
			return
		}
	}
	t.Fatalf("backend %d never waited on a lock", pid)
}

// A bump issued while a write is in flight waits for it, and the write lands;
// a write started while the bump is in flight waits for the bump and then
// matches nothing.
func TestBumpAndWriteSerialiseOnTheEpochRow(t *testing.T) {
	pool, q := shadowLedger(t)
	ctx := context.Background()
	h := newHolder(t, pool)
	old, err := h.bump(ctx)
	if err != nil {
		t.Fatal(err)
	}
	first, second := seedPin(t, q, old), seedPin(t, q, old)

	// 1: the write holds its share lock (its transaction is open); the bump waits.
	writer, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Rollback(ctx) }()
	if n, err := sqlcgen.New(writer).SetReferencePinState(ctx, toFailed(first.ID, old)); err != nil || n != 1 {
		t.Fatalf("in-flight write: rows %d, %v", n, err)
	}
	bumpPID := h.c.Conn().PgConn().PID()
	bumped := make(chan int64, 1)
	go func() {
		e, err := h.bump(ctx)
		if err != nil {
			t.Error(err)
		}
		bumped <- e
	}()
	waitBlocked(t, pool, bumpPID)
	if err := writer.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if e := <-bumped; e != old+1 {
		t.Fatalf("bump = %d, want %d", e, old+1)
	}
	if state, code := pinState(t, pool, first.ID); state != "failed" || code != CodeAddFailed {
		t.Fatalf("the in-flight write did not land: %s/%s", state, code)
	}

	// 2: the bump holds the row (its transaction is open); a stale write waits,
	// then re-reads the new epoch and matches nothing.
	bump, err := h.c.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = bump.Rollback(ctx) }()
	cur, err := sqlcgen.New(bump).BumpReferenceEnrollEpoch(ctx, h.params())
	if err != nil {
		t.Fatal(err)
	}
	stale, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer stale.Release()
	stalePID := stale.Conn().PgConn().PID()
	wrote := make(chan int64, 1)
	go func() {
		n, err := sqlcgen.New(stale.Conn()).SetReferencePinState(ctx, toFailed(second.ID, old+1))
		if err != nil {
			t.Error(err)
		}
		wrote <- n
	}()
	waitBlocked(t, pool, stalePID)
	if err := bump.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if n := <-wrote; n != 0 {
		t.Fatalf("a write started during the bump to %d changed %d rows", cur, n)
	}
	if state, _ := pinState(t, pool, second.ID); state != "enrolling" {
		t.Fatalf("second row = %s; the stale write must not land", state)
	}
}

// ledgerOverShadow is the real ledger for every write and the ledger's own
// reads; the eligibility reads come from the fake, which stands in for the
// view and the videos behind it.
type ledgerOverShadow struct {
	*sqlcgen.Queries
	f *fakeLedger
}

func (l ledgerOverShadow) ListReferenceEnrolmentCandidates(ctx context.Context, a sqlcgen.ListReferenceEnrolmentCandidatesParams) ([]sqlcgen.ListReferenceEnrolmentCandidatesRow, error) {
	return l.f.ListReferenceEnrolmentCandidates(ctx, a)
}

func (l ledgerOverShadow) GetStreamingPlaylist(ctx context.Context, v uuid.UUID) (sqlcgen.StreamingPlaylist, error) {
	return l.f.GetStreamingPlaylist(ctx, v)
}

func (l ledgerOverShadow) PublicReferenceMasterKey(ctx context.Context, v uuid.UUID) (string, error) {
	return l.f.PublicReferenceMasterKey(ctx, v)
}

func (l ledgerOverShadow) ReferenceEnrolmentGate(ctx context.Context, a sqlcgen.ReferenceEnrolmentGateParams) (bool, error) {
	return l.f.ReferenceEnrolmentGate(ctx, a)
}

// The loop takes an epoch, the pass starts enrolling under it, and another
// holder bumps during the add: the pass ends with ErrFenced naming the root it
// added (the withdrawal pass ran before it, on the same epoch), and the real ledger holds no root
// and no failure for that video, while the bytes read are still charged.
func TestLoopEndsTheFencedPassWithoutRecordingAFailure(t *testing.T) {
	pool, q := shadowLedger(t)
	ctx := context.Background()
	r := newRig(t)
	v := uuid.New()
	r.video(v)
	e := New(ledgerOverShadow{Queries: q, f: r.l}, r.s, r.n)
	mine, other := newHolder(t, pool), newHolder(t, pool)
	r.n.onAdd = func() {
		if _, err := other.bump(ctx); err != nil { // another holder
			t.Error(err)
		}
	}
	var passErr error
	var withdrew, passEpoch int64
	l := &Loop{Interval: time.Hour, PassTimeout: time.Minute, Lock: newFakeLock(true),
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Settings: func() Settings { return r.set },
		Fence:    mine.bump,
		Pass: func(ctx context.Context, s Settings) (Report, error) {
			rep, err := e.Pass(ctx, s)
			passErr, passEpoch = err, s.Epoch
			return rep, err
		},
		Withdraw: func(_ context.Context, epoch int64) error { withdrew = epoch; return nil }}
	l.once(ctx)
	if !errors.Is(passErr, ErrFenced) || !strings.Contains(passErr.Error(), "bafyroot") || withdrew == 0 || withdrew != passEpoch {
		t.Fatalf("pass = %v, withdrawal epoch = %d; want ErrFenced after a withdrawal on the tenure's epoch", passErr, withdrew)
	}
	var state, code string
	var root *string
	var budget int64
	if err := pool.QueryRow(ctx, `SELECT state, last_error_code, root_cid,
		(SELECT coalesce(sum(bytes), 0)::bigint FROM ipfs_reference_budget_days WHERE consumer = 'enrolment')
		FROM ipfs_reference_pins WHERE video_id = $1`, v).Scan(&state, &code, &root, &budget); err != nil {
		t.Fatal(err)
	}
	if state != "enrolling" || code != "" || root != nil || budget == 0 {
		t.Fatalf("row %s/%q root %v budget %d; the fenced pass must record no root or failure, but charge its reads", state, code, root, budget)
	}
}

// The sweep over the real ledger: a stale epoch moves nothing and so reaches
// no node call; the current one takes an enrolment interrupted after recording
// its root through withdrawing to withdrawn, removing the pin and the block.
func TestSweepOverTheRealLedgerIsFenced(t *testing.T) {
	pool, q := shadowLedger(t)
	ctx := context.Background()
	cur, err := newHolder(t, pool).bump(ctx)
	if err != nil {
		t.Fatal(err)
	}
	row := seedPin(t, q, cur)
	k := newFakeKubo(t)
	root := cidOf(0x70, "interrupted")
	k.blocks[root], k.pins[root] = "", true
	if n, err := q.RecordReferencePinRoot(ctx, sqlcgen.RecordReferencePinRootParams{ID: row.ID, RootCid: root, Epoch: cur}); err != nil || n != 1 {
		t.Fatalf("record root: rows %d, %v", n, err)
	}
	s := NewSweeper(q, k, newFakeLock(true))
	if _, err := s.Pass(ctx, cur-1, 10); !errors.Is(err, ErrFenced) {
		t.Fatalf("stale sweep = %v, want ErrFenced", err)
	}
	if state, _ := pinState(t, pool, row.ID); state != "enrolling" || !k.pins[root] {
		t.Fatalf("state %s, pinned %v; a stale sweep must change nothing", state, k.pins[root])
	}
	if rep, err := s.Pass(ctx, cur, 10); err != nil || rep.Withdrawn != 1 {
		t.Fatalf("sweep = %+v, %v", rep, err)
	}
	if state, code := pinState(t, pool, row.ID); state != "withdrawn" || code != CodeInterrupted || k.pins[root] || len(k.blocks) != 0 {
		t.Fatalf("row %s/%s, pinned %v, blocks %d", state, code, k.pins[root], len(k.blocks))
	}
}
