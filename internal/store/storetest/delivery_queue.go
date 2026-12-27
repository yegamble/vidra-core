// Package storetest holds database fixtures shared by the integration tests of
// more than one package. Nothing outside a _test.go file imports it.
package storetest

import (
	"context"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PrivateDeliveryQueue returns dsn changed so that its connections see a
// federation_deliveries table of their own: a copy of the migrated one, in a
// schema that sits ahead of public on the search_path, so the generated
// queries resolve to it unchanged while every other table is the shared one.
// It is a DSN rather than a pool so that the caller opens it with store.New,
// as production does: with pgx's default pool sizing two claims fired together
// did not overlap once in 40 runs, with store.New's they overlapped in all 40.
//
// ClaimDueDeliveries takes the oldest due rows in the WHOLE table. On the
// shared table that made a test depend on every row it did not create: due
// deliveries other tests had left filled the batch, the claim never reached
// the rows the test had queued, and the suite went red the second time it ran
// against one database. The same claims also leased those foreign rows for
// minutes, out from under whichever package had queued them. Raising the batch
// size only moves the threshold. Here the rows a test queues are the only due
// ones its claims can see, and nothing else can claim them.
//
// LIKE copies columns, defaults, checks and indexes but not triggers, so those
// are copied too: a claim's UPDATE fires the job_runs projection (0083, 0139)
// inside the claiming transaction, and concurrent claims have to get through
// that as well. Foreign keys are not copied.
func PrivateDeliveryQueue(t testing.TB, dsn string) string {
	t.Helper()
	ctx := context.Background()
	const table = "federation_deliveries"
	schema := "delivery_it_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]

	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(admin.Close)

	stmts := []string{
		"CREATE SCHEMA " + schema,
		"CREATE TABLE " + schema + "." + table + " (LIKE public." + table + " INCLUDING ALL)",
	}
	rows, err := admin.Query(ctx,
		`SELECT pg_get_triggerdef(oid) FROM pg_trigger WHERE tgrelid = $1::regclass AND NOT tgisinternal`,
		"public."+table)
	if err != nil {
		t.Fatalf("read %s triggers: %v", table, err)
	}
	for rows.Next() {
		var def string
		if err := rows.Scan(&def); err != nil {
			t.Fatalf("scan trigger: %v", err)
		}
		moved := strings.Replace(def, " ON public."+table+" ", " ON "+schema+"."+table+" ", 1)
		if moved == def {
			t.Fatalf("trigger definition does not name public.%s, cannot copy it: %s", table, def)
		}
		stmts = append(stmts, moved)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read %s triggers: %v", table, err)
	}
	if len(stmts) == 2 {
		t.Fatalf("public.%s has no triggers to copy; the job_runs projection is expected on it", table)
	}
	// Registered before the schema exists so a half-built one is dropped too.
	// The projection rows are the one thing the copied triggers write outside
	// the schema; they go first, while the ids can still be read.
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = admin.Exec(ctx,
			`DELETE FROM job_runs WHERE queue = $1 AND source_id IN (SELECT id::text FROM `+schema+`.`+table+`)`, table)
		if _, err := admin.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE"); err != nil {
			t.Errorf("drop %s: %v", schema, err)
		}
	})
	for _, stmt := range stmts {
		if _, err := admin.Exec(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	// A URL takes the setting as a query parameter, a keyword/value string as
	// one more keyword; pgx passes either to the server as a runtime parameter.
	searchPath := schema + ",public"
	if u, err := url.Parse(dsn); err == nil && strings.HasPrefix(u.Scheme, "postgres") {
		q := u.Query()
		q.Set("search_path", searchPath)
		u.RawQuery = q.Encode()
		return u.String()
	}
	return dsn + " search_path=" + searchPath
}
