package main

import (
	"context"
	"log/slog"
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
