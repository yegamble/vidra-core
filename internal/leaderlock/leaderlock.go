// Package leaderlock elects exactly one instance to run the singleton
// background sweeps.
//
// # The problem
//
// vidra-core's background workers come in two kinds. The ones that CLAIM rows
// from a durable queue are safe to run everywhere — that is the entire point of
// the lease retrofit, and more instances mean more throughput. The ones that
// SWEEP are not: media garbage collection, the scheduled-publish sweeper, the
// upload sweeper, the search and IPFS reconcilers and the rest each walk a table
// (or a bucket) and act on whatever they find. Running them on every instance
// duplicates the work at best, and media GC is destructive.
//
// # Why an advisory lock rather than a lease
//
// A PostgreSQL advisory lock is held by a SESSION, so it is released
// automatically when that session ends — including when the process holding it
// is killed, OOMed or partitioned away and its connection drops. There is no
// lease to renew, no expiry to tune, and no window in which two instances both
// believe they are the leader because a heartbeat was late.
//
// That property depends on holding the lock on a DEDICATED connection.
// pg_advisory_unlock must run on the same session that took the lock, and a
// pooled connection is handed back after every query — so an Elector checks one
// connection out of the pool and keeps it for as long as it is the leader. One
// pinned connection per instance is the price.
//
// # The one caveat worth knowing
//
// A leader that is network-partitioned rather than dead still holds the lock
// until PostgreSQL notices the TCP session is gone (tcp_keepalives_*, minutes by
// default). During that window the singleton sweeps do not run anywhere. That is
// the correct failure to have: sweeps are periodic maintenance, and pausing them
// is safe in a way that running media GC from two instances is not.
package leaderlock

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// SingletonCronClass is the advisory-lock class shared by every singleton-cron
// lock. It uses the TWO-INT form of pg_try_advisory_lock deliberately:
// golang-migrate takes its migration lock with the one-bigint form, and
// PostgreSQL keeps those two forms in separate lock spaces, so a hand-picked key
// here can never collide with a migration in progress.
const SingletonCronClass int32 = 0x7669_6472 // "vidr"

// SingletonCronsKey is the object id for the single lock guarding all singleton
// sweeps. They are elected together rather than individually: the sweeps are
// cheap and periodic, so spreading them across instances buys nothing and would
// cost one pinned connection per lock.
const SingletonCronsKey int32 = 1

// DefaultRetryInterval is how often a follower tries to become leader, and how
// often a leader checks that its connection is still alive. It bounds the gap
// between a leader dying and another instance taking over.
const DefaultRetryInterval = 15 * time.Second

// Elector holds a session-scoped advisory lock for as long as this process is
// the leader. The zero value is not usable; call New.
type Elector struct {
	pool     *pgxpool.Pool
	class    int32
	key      int32
	name     string
	interval time.Duration
	logger   *slog.Logger

	mu     sync.RWMutex
	leader bool
	conn   *pgxpool.Conn
	lost   chan struct{} // closed when the current tenure ends
	since  time.Time     // when the current tenure began

	// connMu serialises every use of the held conn, its unlock and its return to
	// the pool included: a pgx connection is not safe for concurrent use, and
	// ConfirmHeld runs on its caller's goroutine. Users re-read conn under it,
	// so none runs on a connection already given back.
	connMu sync.Mutex
}

// WithInterval sets how often a follower retries and a leader checks its
// connection; a non-positive d keeps DefaultRetryInterval. Call before Run.
func (e *Elector) WithInterval(d time.Duration) *Elector {
	if d > 0 {
		e.interval = d
	}
	return e
}

// Interval is the retry and check interval.
func (e *Elector) Interval() time.Duration { return e.interval }

// LockID is the advisory lock's (class, key), for statements that guard
// themselves on it, so they cannot drift from what the Elector holds.
func (e *Elector) LockID() (class, key int32) { return e.class, e.key }

// Tenure reports the current leadership: a channel closed when it ends (a
// failed check, a ConfirmHeld that finds the lock gone, or shutdown) and when
// it began. ok is false when this instance does not lead. Work done under the
// lock should stop when lost closes; that narrows, but cannot close, the window
// in which a dead session's work overlaps the next leader's.
func (e *Elector) Tenure() (lost <-chan struct{}, since time.Time, ok bool) {
	if e == nil {
		return nil, time.Time{}, false
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	if !e.leader {
		return nil, time.Time{}, false
	}
	return e.lost, e.since, true
}

// ConfirmHeld asks PostgreSQL, on the lock's own session, whether that session
// still holds the lock, instead of trusting the cached flag that verify keeps
// up only once per interval. The query is bounded by checkTimeout, so a silent
// session cannot hold the connection (and verify behind it) for as long as TCP
// takes to give up. A false answer, or an error that is not the caller's own
// cancellation, ends the tenure.
func (e *Elector) ConfirmHeld(ctx context.Context) (bool, error) {
	if e == nil || e.heldConn() == nil {
		return false, nil
	}
	if confirmHeldHook != nil {
		confirmHeldHook()
	}
	e.connMu.Lock()
	// Re-read under connMu: release or stepDown may have given the connection
	// back since the look above, and only the held connection may be used.
	conn := e.heldConn()
	if conn == nil {
		e.connMu.Unlock()
		return false, nil
	}
	qctx, cancel := context.WithTimeout(ctx, e.checkTimeout())
	var held bool
	err := conn.QueryRow(qctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'advisory' AND granted
		AND pid = pg_backend_pid() AND classid = $1::int4::oid AND objid = $2::int4::oid AND objsubid = 2)`,
		e.class, e.key).Scan(&held)
	cancel()
	e.connMu.Unlock()
	if err != nil && ctx.Err() != nil {
		return false, err // the caller gave up; that says nothing about the lock
	}
	if err != nil || !held {
		e.logger.WarnContext(ctx, "leader election: the lock is no longer held on its session; standing down", "lock", e.name)
		e.stepDown(conn)
	}
	return held, err
}

// ErrNotHeld is OnHeldSession's answer when this instance does not lead.
var ErrNotHeld = errors.New("leader election: the lock is not held")

// OnHeldSession runs fn on the session that holds the lock, so a statement can
// guard itself on that session still holding it (pg_locks, pg_backend_pid(), as
// ConfirmHeld does): a holder whose session died cannot run it at all. fn is
// bounded by checkTimeout and holds the connection, so verify waits behind it.
// If fn fails and the connection is closed (pgx closes it on a network error,
// a FATAL from the server or a query cut off by the deadline), the tenure ends
// at once rather than at the next verify.
//
// fn must not call back into the Elector: it runs under the connection mutex,
// which is not re-entrant, so ConfirmHeld or OnHeldSession from inside fn
// deadlocks.
func (e *Elector) OnHeldSession(ctx context.Context, fn func(context.Context, *pgxpool.Conn) error) error {
	if e == nil {
		return ErrNotHeld
	}
	conn, dead, err := e.runOnHeldConn(ctx, fn)
	if heldSessionUnlockedHook != nil {
		heldSessionUnlockedHook()
	}
	if dead {
		e.logger.WarnContext(ctx, "leader election: the lock's session died under held-session work; standing down",
			"lock", e.name, "error", err.Error())
		e.stepDown(conn)
	}
	return err
}

// runOnHeldConn is OnHeldSession's body under connMu. It returns the connection
// fn ran on and whether fn failed on a closed one, decided before letting go of
// connMu: after that a racing release may hand the connection back to the pool,
// so the caller must not read it, only pass it to stepDown.
func (e *Elector) runOnHeldConn(ctx context.Context, fn func(context.Context, *pgxpool.Conn) error) (*pgxpool.Conn, bool, error) {
	e.connMu.Lock()
	defer e.connMu.Unlock()
	conn := e.heldConn() // re-read under connMu: see ConfirmHeld
	if conn == nil {
		return nil, false, ErrNotHeld
	}
	qctx, cancel := context.WithTimeout(ctx, e.checkTimeout())
	defer cancel()
	err := fn(qctx, conn)
	return conn, err != nil && conn.Conn().IsClosed(), err
}

// heldConn is the connection holding the lock, or nil.
func (e *Elector) heldConn() *pgxpool.Conn {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.conn
}

// checkTimeout bounds one check of the held connection: at most one interval,
// so a dead session is noticed within two, and never more than 10 s.
func (e *Elector) checkTimeout() time.Duration { return min(e.interval, 10*time.Second) }

// confirmHeldHook, when set by a test, runs in ConfirmHeld between its first
// look at the held connection and taking connMu.
var confirmHeldHook func()

// heldSessionUnlockedHook, when set by a test, runs in OnHeldSession just after
// it lets go of connMu.
var heldSessionUnlockedHook func()

// New builds an Elector for one lock. name appears in logs. A nil pool yields an
// Elector that is never the leader, which is what a deployment with no database
// wiring should get rather than a panic.
func New(pool *pgxpool.Pool, class, key int32, name string, logger *slog.Logger) *Elector {
	if logger == nil {
		logger = slog.Default()
	}
	return &Elector{
		pool: pool, class: class, key: key, name: name,
		interval: DefaultRetryInterval, logger: logger,
	}
}

// IsLeader reports whether this instance currently holds the lock. Workers call
// it once per tick; a false answer means "skip this tick", never "shut down",
// because leadership can move to this instance at any time.
func (e *Elector) IsLeader() bool {
	if e == nil {
		// A nil Elector means leader election was never wired — single-instance
		// deployments and tests. Everything runs, which is the pre-election
		// behaviour.
		return true
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.leader
}

// Run drives the election until ctx is cancelled. It blocks; call it in a
// goroutine. It attempts acquisition immediately, so an instance starting alone
// becomes leader at once rather than after one interval.
func (e *Elector) Run(ctx context.Context) {
	if e == nil || e.pool == nil {
		return
	}
	defer e.release(context.WithoutCancel(ctx))

	t := time.NewTicker(e.interval)
	defer t.Stop()
	e.step(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			e.step(ctx)
		}
	}
}

// step is one election tick: a follower tries to take the lock, a leader
// verifies it still has one.
func (e *Elector) step(ctx context.Context) {
	if e.IsLeader() {
		e.verify(ctx)
		return
	}
	e.tryAcquire(ctx)
}

func (e *Elector) tryAcquire(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	conn, err := e.pool.Acquire(ctx)
	if err != nil {
		e.logger.WarnContext(ctx, "leader election: could not take a connection", "lock", e.name, "error", err.Error())
		return
	}
	var got bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1, $2)`, e.class, e.key).Scan(&got); err != nil {
		conn.Release()
		e.logger.WarnContext(ctx, "leader election: lock attempt failed", "lock", e.name, "error", err.Error())
		return
	}
	if !got {
		// Someone else leads. Give the connection straight back — holding it
		// would pin one pooled connection per follower for nothing.
		conn.Release()
		return
	}
	e.mu.Lock()
	e.leader = true
	e.conn = conn
	e.lost = make(chan struct{})
	e.since = time.Now()
	e.mu.Unlock()
	e.logger.InfoContext(ctx, "elected leader for the singleton background sweeps", "lock", e.name)
}

// verify checks the held connection is still usable. If it is not, leadership is
// dropped locally so the next tick re-acquires — and PostgreSQL will have
// released the lock itself when the session died.
//
// The check's deadline starts once it holds the connection, not before: a tick
// queued behind slow OnHeldSession work would otherwise ping with an expired
// context and step down from a healthy lock.
func (e *Elector) verify(ctx context.Context) {
	e.connMu.Lock()
	conn := e.heldConn() // under connMu: see ConfirmHeld
	if conn == nil {
		e.connMu.Unlock()
		return
	}
	pctx, cancel := context.WithTimeout(ctx, e.checkTimeout())
	err := conn.Ping(pctx)
	cancel()
	e.connMu.Unlock()
	if err != nil {
		e.logger.WarnContext(ctx, "leader election: lost the connection holding the lock; standing down",
			"lock", e.name, "error", err.Error())
		e.stepDown(conn)
	}
}

// stepDown drops leadership locally and returns the connection to the pool
// WITHOUT unlocking: this path exists precisely because the session is broken,
// so the lock is already gone server-side. It acts only if conn is still the
// held connection, so a late caller cannot end a newer tenure.
func (e *Elector) stepDown(conn *pgxpool.Conn) {
	e.mu.Lock()
	if conn == nil || e.conn != conn {
		e.mu.Unlock()
		return
	}
	e.conn = nil
	e.leader = false
	e.endTenure()
	e.mu.Unlock()
	e.connMu.Lock()
	defer e.connMu.Unlock()
	// Destroy rather than Release: a connection that failed a check must not go
	// back into rotation.
	conn.Conn().Close(context.Background())
	conn.Release()
}

// release gives up leadership cleanly on shutdown. Unlocking explicitly rather
// than relying on the connection closing hands leadership over in seconds
// instead of whenever PostgreSQL notices the session is gone.
func (e *Elector) release(ctx context.Context) {
	e.mu.Lock()
	conn := e.conn
	wasLeader := e.leader
	e.conn = nil
	e.leader = false
	e.endTenure()
	e.mu.Unlock()
	if conn == nil {
		return
	}
	// Every use of conn, its release included, is under connMu, and every user
	// re-reads e.conn (now nil) under it, so none can run on the connection
	// after the pool takes it back.
	e.connMu.Lock()
	defer e.connMu.Unlock()
	if wasLeader {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if _, err := conn.Exec(ctx, `SELECT pg_advisory_unlock($1, $2)`, e.class, e.key); err != nil {
			e.logger.WarnContext(ctx, "leader election: clean unlock failed; the lock will clear when the session ends",
				"lock", e.name, "error", err.Error())
		}
	}
	conn.Release()
}

// endTenure closes the current tenure's channel once. Callers hold mu.
func (e *Elector) endTenure() {
	if e.lost != nil {
		close(e.lost)
		e.lost = nil
	}
}
