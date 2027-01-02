//go:build integration

package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// Filing an account report must work whether the database allows one per person
// ever, or one open one: an app-only rollback runs this release on the next schema.
func TestAccountReportWorksWithEitherIndex(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, err := New(ctx, dsn(t))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(st.Close)

	for name, c := range map[string]struct {
		index  string
		repeat bool
	}{
		"one ever":     {"WHERE reported_user_id IS NOT NULL", false},
		"one open one": {"WHERE reported_user_id IS NOT NULL AND status = 'open'", true},
	} {
		t.Run(name, func(t *testing.T) {
			tx, err := st.Pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(context.Background()) }()
			// A temporary table hides the real one, which other packages' tests use.
			for _, sql := range []string{
				`CREATE TEMP TABLE reports (LIKE public.reports INCLUDING DEFAULTS) ON COMMIT DROP`,
				`CREATE UNIQUE INDEX ON reports (reporter_id, reported_user_id) ` + c.index,
			} {
				if _, err := tx.Exec(ctx, sql); err != nil {
					t.Fatalf("%s: %v", sql, err)
				}
			}
			reporter, reported := uuid.New(), uuid.New()
			q := sqlcgen.New(tx)
			file := func() (uuid.UUID, error) {
				return q.CreateAccountReport(ctx, sqlcgen.CreateAccountReportParams{
					ReporterID: reporter, ReportedUserID: pgtype.UUID{Bytes: reported, Valid: true}, Reason: "spam"})
			}
			first, err := file()
			if err != nil {
				t.Fatalf("first report: %v", err)
			}
			if _, err := file(); !errors.Is(err, pgx.ErrNoRows) {
				t.Fatalf("repeat while open: %v, want no row", err)
			}
			if _, err := q.ResolveReport(ctx, sqlcgen.ResolveReportParams{ID: first, Status: "accepted"}); err != nil {
				t.Fatal(err)
			}
			if _, err := file(); c.repeat && err != nil || !c.repeat && !errors.Is(err, pgx.ErrNoRows) {
				t.Fatalf("repeat once resolved: %v, want filed = %v", err, c.repeat)
			}
		})
	}
}
