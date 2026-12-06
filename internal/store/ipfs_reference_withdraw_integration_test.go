//go:build integration

package store

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// leaving reports whether the ledger's pinned row is listed for withdrawal.
func (l *refLedger) leaving(q *sqlcgen.Queries) bool {
	l.t.Helper()
	rows, err := q.ListReferencePinsLeavingGate(l.ctx, 100000)
	if err != nil {
		l.t.Fatal(err)
	}
	for _, r := range rows {
		if r.VideoID == l.videoID {
			return true
		}
	}
	return false
}

// TestReferencePinsLeavingGate: a pinned row is taken by the withdrawal sweep
// when its video goes private, is unpublished, blocked or deleted, moves to a
// new generation, or gets an open report; an eligible pinned row is not, and
// neither is one whose hold-back merely grew.
func TestReferencePinsLeavingGate(t *testing.T) {
	l := newRefLedger(t)
	l.publicFor(day)
	pin, err := l.insert(l.masterKey, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if l.root(pin.ID, "bafyleaving") != 1 || l.pinned(pin.ID, "bafyleaving") != 1 {
		t.Fatal("fixture: the pin did not reach pinned")
	}
	if l.leaving(l.q) {
		t.Fatal("an eligible pinned row (inside any hold-back) is listed for withdrawal")
	}
	reporter, _ := seedOwnerChannel(l.ctx, t, l.st, "ipfswd")
	for _, tc := range []struct{ name, change string }{
		{"private", "UPDATE videos SET privacy='private' WHERE id=$1"},
		{"unpublished", "UPDATE videos SET state='draft' WHERE id=$1"},
		{"blocked", "INSERT INTO video_blocks(video_id) VALUES($1)"},
		{"deleted", "DELETE FROM videos WHERE id=$1"},
		{"new generation", "UPDATE videos SET transcode_generation=2 WHERE id=$1"},
		{"open report", "INSERT INTO reports (reporter_id, target_type, video_id, reason) VALUES ('" +
			reporter.String() + "', 'video', $1, 'test')"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx, err := l.st.Pool.Begin(l.ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(context.Background()) }()
			if _, err := tx.Exec(l.ctx, tc.change, l.videoID); err != nil {
				t.Fatal(err)
			}
			if !l.leaving(l.q.WithTx(tx)) {
				t.Fatalf("%s: the pinned row is not listed for withdrawal", tc.name)
			}
		})
	}
}

// TestPinnedReferencePinsByRoot finds every pinned row under one root.
func TestPinnedReferencePinsByRoot(t *testing.T) {
	l := newRefLedger(t)
	root := "bafy" + uuid.NewString()
	pin, err := l.insert(l.masterKey, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := l.q.ListPinnedReferencePinsByRoot(l.ctx, root)
	if err != nil || len(rows) != 0 {
		t.Fatalf("before pinning: %v, %v", rows, err)
	}
	if l.root(pin.ID, root) != 1 || l.pinned(pin.ID, root) != 1 {
		t.Fatal("fixture: the pin did not reach pinned")
	}
	if rows, err = l.q.ListPinnedReferencePinsByRoot(l.ctx, root); err != nil || len(rows) != 1 || rows[0].ID != pin.ID {
		t.Fatalf("after pinning: %v, %v", rows, err)
	}
}
