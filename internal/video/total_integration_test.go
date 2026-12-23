//go:build integration

package video_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// TestCountStatementsStopWhereAsked holds every feed and search count to
// stop_after: NULL counts all n rows, and a stop returns min(n, stop), which is
// what video.Total reads as "exactly" or "at least".
func TestCountStatementsStopWhereAsked(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	seedReadPath(t, st, readPathShape{Owners: 5, Videos: 60})
	tx, err := st.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := sqlcgen.New(tx)
	viewer := uuid.New()
	for name, count := range map[string]func(stop *int64) (int64, error){
		"local": func(stop *int64) (int64, error) {
			return q.CountPublicVideosLocal(ctx, sqlcgen.CountPublicVideosLocalParams{StopAfter: stop})
		},
		"viewer": func(stop *int64) (int64, error) {
			return q.CountPublicVideosViewer(ctx, sqlcgen.CountPublicVideosViewerParams{ViewerID: viewer, StopAfter: stop})
		},
		"sorted": func(stop *int64) (int64, error) {
			return q.CountPublicVideosSorted(ctx, sqlcgen.CountPublicVideosSortedParams{
				IncludeRemote: true, ViewerID: pgtype.UUID{Bytes: viewer, Valid: true}, StopAfter: stop,
			})
		},
		"search": func(stop *int64) (int64, error) {
			return q.CountSearchPublicVideos(ctx, sqlcgen.CountSearchPublicVideosParams{Query: "coffee", StopAfter: stop})
		},
		"search scan": func(stop *int64) (int64, error) {
			return q.CountSearchPublicVideosScan(ctx, sqlcgen.CountSearchPublicVideosScanParams{Query: "co", StopAfter: stop})
		},
	} {
		n, err := count(nil)
		if err != nil || n < 3 {
			t.Fatalf("%s: uncapped count = %d, %v; the fixture should match", name, n, err)
		}
		for _, stop := range []int64{1, n - 1, n, n + 1} {
			got, err := count(&stop)
			if err != nil {
				t.Fatalf("%s stop %d: %v", name, stop, err)
			}
			if want := min(n, stop); got != want {
				t.Errorf("%s: stopping at %d of %d rows counted %d, want %d", name, stop, n, got, want)
			}
		}
	}
}
