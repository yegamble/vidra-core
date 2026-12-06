//go:build integration

// Integration test: leader election against a REAL PostgreSQL.
//
// None of this can be tested with a fake. The whole mechanism IS a PostgreSQL
// behaviour: a session-scoped advisory lock that exactly one session can hold
// and that the server releases by itself when that session ends.
//
// Run with:
//
//	DATABASE_URL=postgres://vidra:vidra@localhost:5432/vidra?sslmode=disable \
//	go test -tags=integration -race ./internal/leaderlock/
package leaderlock

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set; skipping integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	// Room for the pinned leader connection plus the test's own queries.
	cfg.MaxConns = 6
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("ping: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// testKey gives each test its own object id so they can run in parallel against
// one database without fighting over the same lock.
func testKey(t *testing.T) int32 {
	t.Helper()
	var h int32 = 17
	for _, c := range t.Name() {
		h = h*31 + int32(c)
	}
	if h < 0 {
		h = -h
	}
	return h
}

// waitFor polls until cond holds or the deadline passes.
func waitFor(t *testing.T, why string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", why)
}

func newFastElector(t *testing.T, pool *pgxpool.Pool, key int32) *Elector {
	t.Helper()
	e := New(pool, SingletonCronClass, key, t.Name(), quietLogger())
	// The production interval is 15s; tests would take minutes at that pace.
	e.interval = 50 * time.Millisecond
	return e
}

// TestExactlyOneInstanceLeads is the contract: run several Electors against one
// database and exactly one of them may believe it is the leader. Without this,
// media garbage collection — which deletes objects — runs on every instance.
func TestExactlyOneInstanceLeads(t *testing.T) {
	pool := testPool(t)
	key := testKey(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const instances = 4
	electors := make([]*Elector, instances)
	for i := range electors {
		electors[i] = newFastElector(t, pool, key)
		go electors[i].Run(ctx)
	}

	countLeaders := func() int {
		n := 0
		for _, e := range electors {
			if e.IsLeader() {
				n++
			}
		}
		return n
	}
	waitFor(t, "one instance to be elected", 5*time.Second, func() bool { return countLeaders() == 1 })

	// And it must STAY one — a follower must never talk itself into leadership on
	// a later tick.
	for range 20 {
		if n := countLeaders(); n != 1 {
			t.Fatalf("%d instances believe they are leader; exactly one may", n)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// TestLeadershipMovesWhenTheLeaderStops proves the takeover half. A leader that
// goes away must not hold the singleton sweeps hostage.
func TestLeadershipMovesWhenTheLeaderStops(t *testing.T) {
	pool := testPool(t)
	key := testKey(t)

	leaderCtx, stopLeader := context.WithCancel(context.Background())
	first := newFastElector(t, pool, key)
	go first.Run(leaderCtx)
	waitFor(t, "the first instance to lead", 5*time.Second, first.IsLeader)

	followerCtx, cancelFollower := context.WithCancel(context.Background())
	defer cancelFollower()
	second := newFastElector(t, pool, key)
	go second.Run(followerCtx)

	// While the first leads, the second must not.
	time.Sleep(300 * time.Millisecond)
	if second.IsLeader() {
		t.Fatal("a second instance became leader while the first still held the lock")
	}

	// The first shuts down cleanly, which unlocks explicitly rather than waiting
	// for PostgreSQL to notice the session is gone.
	stopLeader()
	waitFor(t, "the second instance to take over", 5*time.Second, second.IsLeader)
	if first.IsLeader() {
		t.Error("the stopped instance still reports itself as leader")
	}
}

// TestFollowersDoNotPinConnections guards a resource leak that would only show
// up under scale-out: if a failed acquisition kept its connection, every
// follower would permanently consume one pooled connection for nothing.
//
// Deliberately synchronous. Driving this through Run() and sampling the pool
// races against followers that legitimately hold a connection for the duration
// of one attempt, which measures the sampling instant rather than the property.
func TestFollowersDoNotPinConnections(t *testing.T) {
	pool := testPool(t)
	key := testKey(t)
	ctx := context.Background()

	leader := newFastElector(t, pool, key)
	leader.tryAcquire(ctx)
	if !leader.IsLeader() {
		t.Fatal("the first acquisition did not take the lock on a clean key")
	}
	t.Cleanup(func() { leader.release(context.Background()) })

	base := pool.Stat().AcquiredConns()
	if base != 1 {
		t.Fatalf("the leader holds %d connections, want exactly 1", base)
	}

	// Several followers each attempt and fail. None may keep its connection.
	for i := range 5 {
		f := newFastElector(t, pool, key)
		f.tryAcquire(ctx)
		if f.IsLeader() {
			t.Fatalf("follower %d took a lock the leader already holds", i)
		}
		if got := pool.Stat().AcquiredConns(); got != base {
			t.Fatalf("after follower %d failed to acquire, %d connections are checked out, want %d — "+
				"a follower is pinning a connection it does not need", i, got, base)
		}
	}
}

// TestNilElectorLeadsSoSingleInstanceIsUnaffected pins the degradation path: a
// deployment that never wires election must keep running its sweeps, not stop
// running them.
func TestNilElectorLeadsSoSingleInstanceIsUnaffected(t *testing.T) {
	var e *Elector
	if !e.IsLeader() {
		t.Error("a nil Elector must report leadership so an unwired deployment keeps sweeping")
	}
	e = New(nil, SingletonCronClass, 1, "no-pool", quietLogger())
	// A pool-less Elector never acquires, and Run must return rather than spin.
	done := make(chan struct{})
	go func() { defer close(done); e.Run(context.Background()) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return for a pool-less Elector")
	}
}

// TestTwoIntLockSpaceIsSeparateFromTheOneBigintForm verifies the assumption the
// key choice rests on. golang-migrate takes its migration lock with
// pg_advisory_lock(bigint); this package uses the two-int form specifically
// because PostgreSQL keeps those in different lock spaces. If that were wrong,
// leader election could block a migration — or a migration could silently
// prevent election — and the failure would be baffling.
func TestTwoIntLockSpaceIsSeparateFromTheOneBigintForm(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	// The two-int (class, key) whose bit pattern equals the one-bigint value.
	const class, key int32 = 0x7669_6472, 1
	bigint := int64(class)<<32 | int64(key)

	a, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire a: %v", err)
	}
	defer a.Release()
	b, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire b: %v", err)
	}
	defer b.Release()

	var gotBigint bool
	if err := a.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, bigint).Scan(&gotBigint); err != nil {
		t.Fatalf("bigint lock: %v", err)
	}
	if !gotBigint {
		t.Fatal("could not take the one-bigint lock on a clean database")
	}
	defer func() { _, _ = a.Exec(ctx, `SELECT pg_advisory_unlock($1)`, bigint) }()

	var gotTwoInt bool
	if err := b.QueryRow(ctx, `SELECT pg_try_advisory_lock($1, $2)`, class, key).Scan(&gotTwoInt); err != nil {
		t.Fatalf("two-int lock: %v", err)
	}
	if !gotTwoInt {
		t.Fatal("the two-int lock collided with the one-bigint lock of the same bit pattern; " +
			"the key choice in this package assumes they are separate lock spaces, and a " +
			"golang-migrate migration could therefore block leader election")
	}
	_, _ = b.Exec(ctx, `SELECT pg_advisory_unlock($1, $2)`, class, key)
}

// lockHolderPID is the backend holding key's advisory lock, as pg_locks sees it.
func lockHolderPID(t *testing.T, pool *pgxpool.Pool, key int32) int32 {
	t.Helper()
	var pid int32
	if err := pool.QueryRow(context.Background(), `SELECT pid FROM pg_locks WHERE locktype = 'advisory' AND granted
		AND classid = $1::int4::oid AND objid = $2::int4::oid AND objsubid = 2`, SingletonCronClass, key).Scan(&pid); err != nil {
		t.Fatalf("finding the lock holder: %v", err)
	}
	return pid
}

func closedWithin(ch <-chan struct{}, d time.Duration) bool {
	select {
	case <-ch:
		return true
	case <-time.After(d):
		return false
	}
}

// A caller doing work under the lock needs to know when the lock is gone, and
// must be able to ask the server rather than a cached flag. Killing the lock's
// session is what a crash or partition looks like from PostgreSQL's side.
func TestTenureEndsWhenTheLockSessionDies(t *testing.T) {
	pool := testPool(t)
	key := testKey(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// A long interval: only ConfirmHeld can notice the loss here, not verify.
	e := New(pool, SingletonCronClass, key, t.Name(), quietLogger()).WithInterval(time.Hour)
	go e.Run(ctx)
	waitFor(t, "the elector to lead", 5*time.Second, e.IsLeader)

	lost, since, ok := e.Tenure()
	if !ok || since.IsZero() || closedWithin(lost, 0) {
		t.Fatalf("tenure = %v, %v, %v; want an open tenure", lost, since, ok)
	}
	if held, err := e.ConfirmHeld(ctx); err != nil || !held {
		t.Fatalf("ConfirmHeld = %v, %v while holding the lock", held, err)
	}
	if _, err := pool.Exec(ctx, `SELECT pg_terminate_backend($1)`, lockHolderPID(t, pool, key)); err != nil {
		t.Fatal(err)
	}
	if held, _ := e.ConfirmHeld(ctx); held {
		t.Fatal("ConfirmHeld = true after the lock's session was terminated")
	}
	if !closedWithin(lost, time.Second) || e.IsLeader() {
		t.Fatal("the tenure did not end when ConfirmHeld found the lock gone")
	}
}

// The regular check notices a dead session by itself, and a clean release ends
// the tenure too.
func TestTenureEndsOnVerifyAndOnRelease(t *testing.T) {
	pool := testPool(t)
	key := testKey(t)
	ctx, cancel := context.WithCancel(context.Background())
	e := newFastElector(t, pool, key)
	go e.Run(ctx)
	waitFor(t, "the elector to lead", 5*time.Second, e.IsLeader)
	lost, _, _ := e.Tenure()
	if _, err := pool.Exec(ctx, `SELECT pg_terminate_backend($1)`, lockHolderPID(t, pool, key)); err != nil {
		t.Fatal(err)
	}
	if !closedWithin(lost, 2*time.Second) {
		t.Fatal("verify did not end the tenure after the lock's session died")
	}
	waitFor(t, "the elector to lead again", 5*time.Second, e.IsLeader)
	lost, _, _ = e.Tenure()
	cancel()
	if !closedWithin(lost, 2*time.Second) {
		t.Fatal("release did not end the tenure")
	}
}

// ConfirmHeld runs on its caller's goroutine. If shutdown releases the
// connection between ConfirmHeld's first look and its query, it must answer
// "not held", never use the connection the pool already took back.
func TestConfirmHeldRacingReleaseUsesNoReleasedConnection(t *testing.T) {
	pool := testPool(t)
	key := testKey(t)
	ctx, cancel := context.WithCancel(context.Background())
	e := newFastElector(t, pool, key)
	ran := make(chan struct{})
	go func() { e.Run(ctx); close(ran) }()
	waitFor(t, "the elector to lead", 5*time.Second, e.IsLeader)

	paused, resume := make(chan struct{}), make(chan struct{})
	confirmHeldHook = func() { close(paused); <-resume }
	defer func() { confirmHeldHook = nil }()
	type answer struct {
		held bool
		err  error
	}
	got := make(chan answer, 1)
	go func() { h, err := e.ConfirmHeld(context.Background()); got <- answer{h, err} }()
	<-paused
	cancel()
	<-ran // release has given the connection back
	close(resume)
	if a := <-got; a.held || a.err != nil {
		t.Fatalf("ConfirmHeld after release = %v, %v; want false, nil", a.held, a.err)
	}
}

// OnHeldSession decides whether the session died while it still holds the
// connection: once it lets go, a racing release may hand the connection back to
// the pool, and reading it then is a use of a connection it no longer owns.
func TestOnHeldSessionRacingReleaseReadsNoReleasedConnection(t *testing.T) {
	pool := testPool(t)
	key := testKey(t)
	e := New(pool, SingletonCronClass, key, t.Name(), quietLogger()).WithInterval(time.Hour)
	e.tryAcquire(context.Background())
	if !e.IsLeader() {
		t.Fatal("did not take the lock on a clean key")
	}
	released := make(chan struct{})
	// Let the racing release finish before OnHeldSession goes on, so a read of
	// the connection after letting go of it is caught every time, not only when
	// the scheduler happens to interleave them.
	heldSessionUnlockedHook = func() { <-released }
	defer func() { heldSessionUnlockedHook = nil }()
	err := e.OnHeldSession(context.Background(), func(ctx context.Context, c *pgxpool.Conn) error {
		go func() { e.release(context.Background()); close(released) }()
		time.Sleep(20 * time.Millisecond) // release is now waiting for the connection
		_ = c.Conn().Close(ctx)
		return errors.New("the session went away")
	})
	<-released
	if err == nil || e.IsLeader() {
		t.Fatalf("err = %v, leader = %v; want the callback's error and no leadership", err, e.IsLeader())
	}
}

// ConfirmHeld bounds its own query by the check interval, so a silent session
// cannot hold connMu (and verify behind it) for as long as TCP takes to give up.
// What this can show without a network fault: the bound applies, and hitting it
// ends the tenure. A caller's own cancellation is not evidence the lock is gone.
func TestConfirmHeldIsBoundedAndACallerCancelIsNotALoss(t *testing.T) {
	pool := testPool(t)
	key := testKey(t)
	e := newFastElector(t, pool, key)
	e.tryAcquire(context.Background())
	t.Cleanup(func() { e.release(context.Background()) })
	if !e.IsLeader() {
		t.Fatal("did not take the lock on a clean key")
	}
	done, cancel := context.WithCancel(context.Background())
	cancel()
	if held, err := e.ConfirmHeld(done); held || err == nil || !e.IsLeader() {
		t.Fatalf("cancelled caller: ConfirmHeld = %v, %v, leader = %v; want an error and the tenure kept", held, err, e.IsLeader())
	}
	e.interval = time.Nanosecond // the bound is min(interval, 10s): already past
	if held, err := e.ConfirmHeld(context.Background()); held || !errors.Is(err, context.DeadlineExceeded) || e.IsLeader() {
		t.Fatalf("past the bound: ConfirmHeld = %v, %v, leader = %v; want a deadline error and the tenure ended", held, err, e.IsLeader())
	}
}

// OnHeldSession runs on the session that holds the lock, under a deadline, and
// refuses to run at all without leadership.
func TestOnHeldSessionRunsOnTheLockSession(t *testing.T) {
	pool := testPool(t)
	key := testKey(t)
	e := newFastElector(t, pool, key)
	if err := e.OnHeldSession(context.Background(), func(context.Context, *pgxpool.Conn) error {
		t.Error("ran without leadership")
		return nil
	}); !errors.Is(err, ErrNotHeld) {
		t.Fatalf("not leading: err = %v, want ErrNotHeld", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go e.Run(ctx)
	waitFor(t, "leadership", 5*time.Second, e.IsLeader)
	var pid int32
	if err := e.OnHeldSession(ctx, func(ctx context.Context, c *pgxpool.Conn) error {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("no deadline on the held-session call")
		}
		return c.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid)
	}); err != nil {
		t.Fatal(err)
	}
	if want := lockHolderPID(t, pool, key); pid != want {
		t.Fatalf("ran on backend %d, the lock is held by %d", pid, want)
	}
}

// A verify tick queued behind slow held-session work must still get a whole
// check on the healthy session. Two callers each holding the connection for
// 0.9 of the check timeout put verify past a deadline started before it took
// the connection: it would ping with an expired context and step down from a
// lock it still holds.
func TestVerifyQueuedBehindSlowHeldSessionWorkKeepsTheLock(t *testing.T) {
	pool := testPool(t)
	key := testKey(t)
	e := newFastElector(t, pool, key).WithInterval(400 * time.Millisecond)
	e.tryAcquire(context.Background())
	t.Cleanup(func() { e.release(context.Background()) })
	if !e.IsLeader() {
		t.Fatal("did not take the lock on a clean key")
	}
	pid := lockHolderPID(t, pool, key)
	lost, _, _ := e.Tenure()
	slow := func(context.Context, *pgxpool.Conn) error { time.Sleep(e.checkTimeout() * 9 / 10); return nil }

	first := make(chan error, 1)
	started := make(chan struct{})
	go func() {
		first <- e.OnHeldSession(context.Background(), func(ctx context.Context, c *pgxpool.Conn) error {
			close(started)
			return slow(ctx, c)
		})
	}()
	<-started
	second := make(chan error, 1)
	go func() { second <- e.OnHeldSession(context.Background(), slow) }()
	time.Sleep(20 * time.Millisecond) // the second caller queues for the connection first
	e.verify(context.Background())
	for _, ch := range []chan error{first, second} {
		if err := <-ch; err != nil {
			t.Fatalf("held-session work failed: %v", err)
		}
	}
	if !e.IsLeader() || closedWithin(lost, 0) {
		t.Fatal("verify stepped down from a healthy lock it waited behind slow held-session work for")
	}
	if got := lockHolderPID(t, pool, key); got != pid {
		t.Fatalf("lock holder backend = %d, want the unchanged %d", got, pid)
	}
}

// When held-session work fails because the lock's session is dead, the tenure
// ends at once rather than at the next verify; an ordinary error keeps it.
func TestOnHeldSessionStepsDownWhenTheSessionIsDead(t *testing.T) {
	pool := testPool(t)
	key := testKey(t)
	e := New(pool, SingletonCronClass, key, t.Name(), quietLogger()).WithInterval(time.Hour)
	e.tryAcquire(context.Background())
	t.Cleanup(func() { e.release(context.Background()) })
	if !e.IsLeader() {
		t.Fatal("did not take the lock on a clean key")
	}
	lost, _, _ := e.Tenure()
	boom := errors.New("boom")
	if err := e.OnHeldSession(context.Background(), func(context.Context, *pgxpool.Conn) error { return boom }); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom", err)
	}
	if !e.IsLeader() || closedWithin(lost, 0) {
		t.Fatal("an ordinary callback error ended the tenure")
	}
	pid := lockHolderPID(t, pool, key)
	if _, err := pool.Exec(context.Background(), `SELECT pg_terminate_backend($1)`, pid); err != nil {
		t.Fatal(err)
	}
	err := e.OnHeldSession(context.Background(), func(ctx context.Context, c *pgxpool.Conn) error {
		_, err := c.Exec(ctx, `SELECT 1`)
		return err
	})
	if err == nil {
		t.Fatal("a query on a terminated session succeeded")
	}
	// The hour-long interval rules out verify: only OnHeldSession can end it.
	if e.IsLeader() || !closedWithin(lost, time.Second) {
		t.Fatal("the tenure did not end when held-session work found the session dead")
	}
}
