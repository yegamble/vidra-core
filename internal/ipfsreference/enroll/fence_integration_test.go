//go:build integration

package enroll

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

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

// A stale epoch changes no row in any fenced write; the current one does.
func TestFencedWritesRefuseAStaleEpoch(t *testing.T) {
	pool, q := shadowLedger(t)
	ctx := context.Background()
	cur, err := q.BumpReferenceEnrollEpoch(ctx)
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
	if _, err := q.AddReferenceBudgetBytes(ctx, sqlcgen.AddReferenceBudgetBytesParams{Consumer: "enrolment", Bytes: 5,
		Epoch: stale}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("stale budget: %v, want no row", err)
	}
	var pins, objects, budget int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM ipfs_reference_pins), (SELECT count(*) FROM ipfs_reference_objects),
		(SELECT count(*) FROM ipfs_reference_budget_days)`).Scan(&pins, &objects, &budget); err != nil {
		t.Fatal(err)
	}
	if state, _ := pinState(t, pool, row.ID); pins != 1 || objects != 0 || budget != 0 || state != "enrolling" {
		t.Fatalf("pins %d objects %d budget %d state %s; a stale write must change nothing", pins, objects, budget, state)
	}
	if held, err := q.ReferenceEnrollEpochHeld(ctx, stale); err != nil || held {
		t.Fatalf("stale epoch held = %v, %v", held, err)
	}
	if n, err := q.SetReferencePinState(ctx, toFailed(row.ID, cur)); err != nil || n != 1 {
		t.Fatalf("current set state: rows %d, %v", n, err)
	}
	if _, err := q.AddReferenceBudgetBytes(ctx, sqlcgen.AddReferenceBudgetBytesParams{Consumer: "enrolment", Bytes: 5, Epoch: cur}); err != nil {
		t.Fatalf("current budget: %v", err)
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
	old, err := q.BumpReferenceEnrollEpoch(ctx)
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
	bumper, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer bumper.Release()
	bumpPID := bumper.Conn().PgConn().PID()
	bumped := make(chan int64, 1)
	go func() {
		e, err := sqlcgen.New(bumper.Conn()).BumpReferenceEnrollEpoch(ctx)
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
	bump, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = bump.Rollback(ctx) }()
	cur, err := sqlcgen.New(bump).BumpReferenceEnrollEpoch(ctx)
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
// holder bumps during the add: the pass ends with ErrFenced, the withdrawal
// pass does not run, and the real ledger holds no root, no failure and no
// budget charge for that video.
func TestLoopEndsTheFencedPassWithoutRecordingAFailure(t *testing.T) {
	pool, q := shadowLedger(t)
	ctx := context.Background()
	r := newRig(t)
	v := uuid.New()
	r.video(v)
	e := New(ledgerOverShadow{Queries: q, f: r.l}, r.s, r.n)
	r.n.onAdd = func() {
		if _, err := q.BumpReferenceEnrollEpoch(ctx); err != nil { // another holder
			t.Error(err)
		}
	}
	var passErr error
	withdrew := false
	l := &Loop{Interval: time.Hour, PassTimeout: time.Minute, Lock: newFakeLock(true),
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Settings: func() Settings { return r.set },
		Fence:    q.BumpReferenceEnrollEpoch,
		Pass: func(ctx context.Context, s Settings) (Report, error) {
			rep, err := e.Pass(ctx, s)
			passErr = err
			return rep, err
		},
		Withdraw: func(context.Context) error { withdrew = true; return nil }}
	l.once(ctx)
	if !errors.Is(passErr, ErrFenced) || withdrew {
		t.Fatalf("pass = %v, withdrew = %v; want ErrFenced and no withdrawal", passErr, withdrew)
	}
	var state, code string
	var root *string
	var budget int
	if err := pool.QueryRow(ctx, `SELECT state, last_error_code, root_cid, (SELECT count(*) FROM ipfs_reference_budget_days)
		FROM ipfs_reference_pins WHERE video_id = $1`, v).Scan(&state, &code, &root, &budget); err != nil {
		t.Fatal(err)
	}
	if state != "enrolling" || code != "" || root != nil || budget != 0 {
		t.Fatalf("row %s/%q root %v budget rows %d; the fenced pass must record nothing after the bump", state, code, root, budget)
	}
}
