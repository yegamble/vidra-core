//go:build integration

package enroll

import (
	"context"
	"io"
	"log/slog"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vidra/vidra-core/internal/leaderlock"
)

// Two enrollers against one real Postgres, each with its own pool (its own
// sessions), the way two processes would run: exactly one of them runs passes.
func TestTwoEnrollersOnlyOneRunsPasses(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set; skipping integration test")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	var passes [2]atomic.Int64
	done := make(chan struct{}, 2)
	for i := range passes {
		pool, err := pgxpool.New(ctx, dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		lock := leaderlock.New(pool, leaderlock.SingletonCronClass, LockKey, "test-enroll", quiet)
		go lock.Run(ctx)
		l := Loop{Interval: 10 * time.Millisecond, Locked: lock.IsLeader, Settings: func() Settings { return Settings{} },
			Pass: func(context.Context, Settings) (Report, error) { passes[i].Add(1); return Report{}, nil }, Logger: quiet}
		go func() { l.Run(ctx); done <- struct{}{} }()
	}
	deadline := time.Now().Add(10 * time.Second)
	for passes[0].Load()+passes[1].Load() < 20 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	<-done
	a, b := passes[0].Load(), passes[1].Load()
	if (a == 0) == (b == 0) {
		t.Fatalf("passes = %d and %d; exactly one enroller must run them", a, b)
	}
}
