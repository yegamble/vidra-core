package main

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// The poller-tick heartbeat must stop while the loop is hung, or a wedged pass
// keeps reading as a live enroller on the status page.
func TestEnrollHeartbeatTickSkippedWhileTheLoopIsHung(t *testing.T) {
	healthy, ticks := false, 0
	tick := enrollHeartbeatTick(func(time.Time) bool { return healthy }, func(context.Context, *slog.Logger) { ticks++ })
	tick(context.Background(), nil)
	if ticks != 0 {
		t.Fatal("heartbeat written while the loop is hung")
	}
	healthy = true
	tick(context.Background(), nil)
	if ticks != 1 {
		t.Fatal("heartbeat not written while the loop is healthy")
	}
}

// An idle withdrawal pass (every count zero) logs nothing at Info: it runs
// every interval.
func TestSweepLogIsQuietWhenIdle(t *testing.T) {
	var buf bytes.Buffer
	lg := slog.New(slog.NewTextHandler(&buf, nil))
	logSweep(lg, 0, 0, 0)
	logSweep(lg, 0, 3, 0) // only rows still waiting: Debug
	if buf.Len() != 0 {
		t.Fatalf("an idle or pending-only sweep logged at Info: %q", buf.String())
	}
	logSweep(lg, 0, 0, 1)
	if !strings.Contains(buf.String(), "healed=1") {
		t.Fatalf("a sweep that healed logged %q", buf.String())
	}
}
