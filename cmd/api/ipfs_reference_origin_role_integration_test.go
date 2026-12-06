//go:build integration

package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// The origin is the most exposed piece of the reference tier, so it connects
// as a member of the NOLOGIN group role that migration 0203 creates, never with
// the api's credentials. These tests run its real ledger, budget and settings
// paths as such a member and prove what the membership cannot do.

// originMemberDSN makes a throwaway LOGIN role in the group with the two
// statements docs/operations.md gives the operator, and returns a DSN for it.
func originMemberDSN(t *testing.T, adminDSN string) string {
	t.Helper()
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	name := "vidra_origin_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	password := strings.ReplaceAll(uuid.NewString(), "-", "")
	login := pgx.Identifier{name}.Sanitize()
	for _, sql := range []string{
		`CREATE ROLE ` + login + ` LOGIN PASSWORD '` + password + `'`,
		`GRANT ` + originGroupRole + ` TO ` + login,
	} {
		if _, err := admin.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", strings.SplitN(sql, " PASSWORD", 2)[0], err)
		}
	}
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), `DROP OWNED BY `+login+`; DROP ROLE IF EXISTS `+login) })
	u, err := url.Parse(adminDSN)
	if err != nil || u.Scheme == "" {
		t.Fatalf("DATABASE_URL must be a postgres:// URL for this test (err=%v)", err)
	}
	u.User = url.UserPassword(name, password)
	return u.String()
}

func wantDenied(t *testing.T, what string, err error) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Errorf("%s as the origin role: err=%v, want permission denied (42501)", what, err)
	}
}

// wantDeniedOn is wantDenied for one table: permission denied names it.
func wantDeniedOn(t *testing.T, what, table string, err error) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" || pgErr.Message != "permission denied for table "+table {
		t.Errorf("%s as the origin role: err=%v, want permission denied for table %s", what, err, table)
	}
}

// TestIPFSReferenceOriginRunsAsItsGroupRole starts the origin as a member of
// the group (startup reads the settings and writes today's enrolment counter
// before it listens), serves an approved object through the eligibility view,
// re-reads the settings version and flushes the gateway counter. The same
// connection cannot read a table outside its grants or write the ledger.
func TestIPFSReferenceOriginRunsAsItsGroupRole(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set; skipping ipfs-reference-origin integration test")
	}
	f := startOriginFixtureAs(t, dsn, originMemberDSN(t, dsn))
	var who string
	if err := f.serve.Pool.QueryRow(f.ctx, `SELECT current_user`).Scan(&who); err != nil || !strings.HasPrefix(who, "vidra_origin_test_") {
		t.Fatalf("origin connected as %q (err=%v), want the throwaway member", who, err)
	}

	v := f.video()
	before := f.gatewayBytesToday()
	f.served(v)
	deadline := time.Now().Add(5 * time.Second)
	for f.gatewayBytesToday()-before < int64(len(v.body)) {
		if time.Now().After(deadline) {
			t.Fatalf("gateway budget grew by %d, want at least %d", f.gatewayBytesToday()-before, len(v.body))
		}
		time.Sleep(200 * time.Millisecond)
	}
	_, poller, err := originSettings(f.ctx, f.serve.Queries())
	if err != nil {
		t.Fatal(err)
	}
	if err := poller.Prime(f.ctx); err != nil {
		t.Fatalf("settings version as the origin role: %v", err)
	}

	q := f.serve.Queries()
	exec := func(sql string) error { _, err := f.serve.Pool.Exec(f.ctx, sql); return err }
	var n int64
	wantDenied(t, "read users", f.serve.Pool.QueryRow(f.ctx, `SELECT count(*) FROM users`).Scan(&n))
	// The ledger writes also read the 0206 epoch, which the role cannot read
	// either; the denial must be for the ledger table itself.
	_, err = q.SetReferencePinState(f.ctx, sqlcgen.SetReferencePinStateParams{ID: v.pin, FromState: "pinned", ToState: "withdrawing"})
	wantDeniedOn(t, "withdraw a pin", "ipfs_reference_pins", err)
	_, err = q.InsertReferenceObject(f.ctx, sqlcgen.InsertReferenceObjectParams{Oid: strings.Repeat("f", 64), PinID: v.pin,
		RelPath: "x.m4s", ObjectKey: "streaming-playlists/x.m4s", Size: 1})
	wantDeniedOn(t, "enrol an object", "ipfs_reference_objects", err)
	wantDenied(t, "delete an object", exec(`DELETE FROM ipfs_reference_objects WHERE false`))
	wantDenied(t, "delete a budget day", exec(`DELETE FROM ipfs_reference_budget_days WHERE false`))
	wantDenied(t, "change a setting", exec(`UPDATE instance_settings SET value = value WHERE false`))
	_, err = q.BumpSettingsVersion(f.ctx)
	wantDenied(t, "bump the settings version", err)
}

// TestIPFSReferenceOriginGroupRoleGrants pins the group's whole privilege set
// on the public schema, so a later migration cannot widen it unnoticed.
func TestIPFSReferenceOriginGroupRoleGrants(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set; skipping ipfs-reference-origin integration test")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	var attrsOK bool
	if err := conn.QueryRow(ctx, `SELECT NOT (rolcanlogin OR rolsuper OR rolcreatedb OR rolcreaterole OR rolreplication OR rolbypassrls)
		FROM pg_roles WHERE rolname = $1`, originGroupRole).Scan(&attrsOK); err != nil || !attrsOK {
		t.Fatalf("group role %s: attributes ok=%v err=%v, want an existing NOLOGIN role with no attributes", originGroupRole, attrsOK, err)
	}
	rows, err := conn.Query(ctx, `
		SELECT c.relname || ':' || p.priv
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		CROSS JOIN unnest(ARRAY['SELECT','INSERT','UPDATE','DELETE','TRUNCATE','REFERENCES','TRIGGER']) AS p(priv)
		WHERE n.nspname = 'public' AND c.relkind IN ('r','p','v','m','f')
		  AND (has_table_privilege($1, c.oid, p.priv)
		    OR (p.priv IN ('SELECT','INSERT','UPDATE','REFERENCES') AND has_any_column_privilege($1, c.oid, p.priv)))
		UNION ALL
		SELECT c.relname || ':sequence' FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND CASE WHEN c.relkind = 'S' THEN has_sequence_privilege($1, c.oid, 'SELECT,USAGE,UPDATE') ELSE false END
		UNION ALL
		SELECT 'schema:CREATE' WHERE has_schema_privilege($1, 'public', 'CREATE')
		UNION ALL
		SELECT 'database:CREATE' WHERE has_database_privilege($1, current_database(), 'CREATE')
		ORDER BY 1`, originGroupRole)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"instance_settings:SELECT",
		"ipfs_public_reference_videos:SELECT",
		"ipfs_reference_budget_days:SELECT",
		"ipfs_reference_objects:SELECT",
		"ipfs_reference_pins:SELECT",
		"settings_version:SELECT",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("privileges of %s:\n got  %v\n want %v", originGroupRole, got, want)
	}
}

// TestIPFSReferenceOriginBudgetIsAddOnly: the origin's role can only add a
// delta >= 0 to its own two counters, never lower, reset or touch swarm.
func TestIPFSReferenceOriginBudgetIsAddOnly(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set; skipping ipfs-reference-origin integration test")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = admin.Close(ctx) }()
	member, err := pgx.Connect(ctx, originMemberDSN(t, dsn))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = member.Close(ctx) }()
	owner := func(consumer string, n int64) int64 {
		t.Helper()
		total, err := sqlcgen.New(admin).AddReferenceBudgetBytes(ctx, sqlcgen.AddReferenceBudgetBytesParams{Consumer: consumer, Bytes: n})
		if err != nil {
			t.Fatalf("owner add %s: %v", consumer, err)
		}
		return total
	}
	swarm, before := owner("swarm", 7), owner("enrolment", 0)
	q := sqlcgen.New(member)
	if got, err := q.AddReferenceOriginBudgetBytes(ctx, sqlcgen.AddReferenceOriginBudgetBytesParams{Consumer: "enrolment", Bytes: 5}); err != nil || got != before+5 {
		t.Fatalf("add 5 enrolment bytes: total=%d err=%v, want %d", got, err, before+5)
	}
	if _, err := q.AddReferenceOriginBudgetBytes(ctx, sqlcgen.AddReferenceOriginBudgetBytesParams{Consumer: "enrolment", Bytes: -1}); err == nil {
		t.Error("a negative delta was accepted")
	}
	_, err = q.AddReferenceOriginBudgetBytes(ctx, sqlcgen.AddReferenceOriginBudgetBytesParams{Consumer: "swarm", Bytes: 1})
	wantDenied(t, "add to the swarm counter", err)
	exec := func(sql string) error { _, err := member.Exec(ctx, sql); return err }
	wantDenied(t, "reset a counter", exec(`UPDATE ipfs_reference_budget_days SET bytes = 0`))
	wantDenied(t, "insert a counter", exec(`INSERT INTO ipfs_reference_budget_days (day, consumer, bytes)
		VALUES ((now() AT TIME ZONE 'UTC')::date + 1, 'enrolment', 0)`))
	if got := owner("swarm", 0); got != swarm {
		t.Errorf("swarm counter moved from %d to %d", swarm, got)
	}
}

// The owner, a non-member and a member that can write the ledger are refused;
// a plain member starts in TestIPFSReferenceOriginStartsWithOnlyItsVariables.
func TestIPFSReferenceOriginRefusesBroadCredentials(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set; skipping ipfs-reference-origin integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	outside, writer := originMemberDSN(t, dsn), originMemberDSN(t, dsn)
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = admin.Close(context.Background()) }()
	for sql, member := range map[string]string{`REVOKE ` + originGroupRole + ` FROM %s`: outside, `GRANT INSERT ON ipfs_reference_pins TO %s`: writer} {
		u, _ := url.Parse(member)
		if _, err := admin.Exec(ctx, fmt.Sprintf(sql, pgx.Identifier{u.User.Username()}.Sanitize())); err != nil {
			t.Fatal(err)
		}
	}
	for want, d := range map[string]string{"owns": dsn, "does not inherit": outside, "can write the reference ledger": writer} {
		env := map[string]string{"DATABASE_URL": d, "IPFS_REFERENCE_ORIGIN_ADDR": "127.0.0.1:8785",
			"STORAGE_BACKEND": "local", "STORAGE_LOCAL_ROOT": t.TempDir()}
		err := runIPFSReferenceOriginWith(ctx, func(k string) (string, bool) { v, ok := env[k]; return v, ok })
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "member of "+originGroupRole) {
			t.Errorf("origin as %q: err=%v, want a refusal (%s) naming %s", want, err, want, originGroupRole)
		}
	}
}
