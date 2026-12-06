//go:build integration

package enroll

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vidra/vidra-core/internal/leaderlock"
)

// Two enrollers against one real Postgres, each with its own pool (its own
// sessions), the way two processes would run. Exactly one runs a pass; when its
// lock session is killed mid-pass, its pass is cancelled before ANY next pass
// starts. Either enroller may win the lock again (the killed holder's process
// is alive and retries), so the test asserts the ordering, not the winner.
func TestKilledLockSessionCancelsThePassBeforeTheNextHolderStarts(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set; skipping integration test")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	var mu sync.Mutex
	var events []string
	note := func(s string) { mu.Lock(); events = append(events, s); mu.Unlock() }
	seen := func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(events) }
	const check = 50 * time.Millisecond
	var wg sync.WaitGroup
	for i := range 2 {
		pool, err := pgxpool.New(ctx, dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		lock := leaderlock.New(pool, leaderlock.SingletonCronClass, LockKey, "test-enroll", quiet).WithInterval(check)
		l := &Loop{Interval: 10 * time.Millisecond, PassTimeout: time.Minute, Settle: 3 * check, Lock: lock,
			Settings: func() Settings { return Settings{} }, Logger: quiet,
			Pass: func(ctx context.Context, _ Settings) (Report, error) {
				note(fmt.Sprintf("start %d", i))
				<-ctx.Done()
				note(fmt.Sprintf("cancel %d", i))
				return Report{}, ctx.Err()
			}}
		wg.Add(2)
		go func() { defer wg.Done(); lock.Run(ctx) }()
		go func() { defer wg.Done(); l.Run(ctx) }()
	}
	waitEvent := func(match func(string) bool) string {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			for _, e := range seen() {
				if match(e) {
					return e
				}
			}
		}
		t.Fatalf("timed out; events = %v", seen())
		return ""
	}
	first := waitEvent(func(e string) bool { return e[:5] == "start" })
	holder := first[6:]
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	if _, err := admin.Exec(ctx, `SELECT pg_terminate_backend(pid) FROM pg_locks WHERE locktype = 'advisory' AND granted
		AND classid = $1::int4::oid AND objid = $2::int4::oid AND objsubid = 2`, leaderlock.SingletonCronClass, LockKey); err != nil {
		t.Fatal(err)
	}
	// The second "start" is the next pass anywhere, by either enroller.
	var got []string
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if got = seen(); countPrefix(got, "start") >= 2 {
			break
		}
	}
	next := slices.IndexFunc(got[1:], func(e string) bool { return e[:5] == "start" }) + 1
	if c := slices.Index(got, "cancel "+holder); next < 1 || c < 0 || c > next {
		t.Fatalf("events = %v; the killed holder's pass must be cancelled before the next pass starts", got)
	}
	cancel()
	wg.Wait()
}

func countPrefix(events []string, p string) int {
	n := 0
	for _, e := range events {
		if len(e) >= len(p) && e[:len(p)] == p {
			n++
		}
	}
	return n
}
