//go:build integration

package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestMigration0203OriginRole: the up grants in a database whose cluster
// already has the role (another database, or an operator who re-created it
// after a restore) and re-runs cleanly; the down revokes this database's grants
// without failing while another database still depends on the cluster-wide
// role, and the up applies again after it.
func TestMigration0203OriginRole(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	conn := scratchDB(ctx, t, "originrole")
	var up0203 upMigration
	for _, m := range loadUpMigrations(t) {
		if m.version <= 203 {
			applyMigration(ctx, t, conn, m)
		}
		if m.version == 203 {
			up0203 = m
		}
	}
	if up0203.path == "" {
		t.Fatal("migration 0203 not found")
	}
	granted := func() bool {
		t.Helper()
		var ok bool
		if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'vidra_ipfs_reference_origin')
			AND has_table_privilege('vidra_ipfs_reference_origin', 'ipfs_reference_budget_days', 'UPDATE')
			AND has_table_privilege('vidra_ipfs_reference_origin', 'ipfs_public_reference_videos', 'SELECT')`).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !granted() {
		t.Fatal("after 0203 up the origin role lacks its grants")
	}
	applyMigration(ctx, t, conn, up0203) // a second run must be a no-op, not an error
	down, err := os.ReadFile(filepath.Join("..", "..", "migrations", "0203_ipfs_reference_origin_role.down.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, string(down)); err != nil {
		t.Fatalf("0203 down: %v", err)
	}
	if granted() {
		t.Fatal("after 0203 down the origin role still holds its grants in this database")
	}
	applyMigration(ctx, t, conn, up0203)
	if !granted() {
		t.Fatal("after 0203 down and up again the origin role lacks its grants")
	}
}

// TestMigration0204OriginRoleHardening: up/down swap the counter writes and the
// function; a LOGIN role (a throwaway name, not the shared role) loses all.
func TestMigration0204OriginRoleHardening(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	conn := scratchDB(ctx, t, "originharden")
	for _, m := range loadUpMigrations(t) {
		if m.version <= 204 {
			applyMigration(ctx, t, conn, m)
		}
	}
	const group = "vidra_ipfs_reference_origin"
	run := func(file, role string) {
		t.Helper()
		b, err := os.ReadFile(filepath.Join("..", "..", "migrations", file))
		if err == nil {
			_, err = conn.Exec(ctx, strings.ReplaceAll(string(b), group, role))
		}
		if err != nil {
			t.Fatalf("%s as %s: %v", file, role, err)
		}
	}
	privs := func(role string) (s string) {
		t.Helper()
		if err := conn.QueryRow(ctx, `SELECT concat_ws(',',
			CASE WHEN has_table_privilege($1, 'ipfs_reference_budget_days', 'SELECT') THEN 'select' END,
			CASE WHEN has_table_privilege($1, 'ipfs_reference_budget_days', 'INSERT,UPDATE') THEN 'write' END,
			CASE WHEN has_function_privilege($1, to_regprocedure('ipfs_reference_origin_add_budget_bytes(text,bigint)'), 'EXECUTE') THEN 'execute' END)`,
			role).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	const up, down = "0204_ipfs_reference_origin_budget_function.up.sql", "0204_ipfs_reference_origin_budget_function.down.sql"
	if got := privs(group); got != "select,execute" {
		t.Fatalf("after 0204 up the group role holds %q, want select,execute", got)
	}
	run(up, group) // a second run must be a no-op, not an error
	if run(down, group); privs(group) != "select,write" {
		t.Fatalf("after 0204 down the group role holds %q, want 0203's select,write", privs(group))
	}
	run(up, group)
	rnd := make([]byte, 6)
	_, _ = rand.Read(rnd)
	stand := "vidra_origin_mig_" + hex.EncodeToString(rnd)
	t.Cleanup(func() {
		_, _ = conn.Exec(context.Background(), `DROP OWNED BY `+stand)
		_, _ = conn.Exec(context.Background(), `DROP ROLE IF EXISTS `+stand)
	})
	run("0203_ipfs_reference_origin_role.up.sql", stand)
	if _, err := conn.Exec(ctx, `ALTER ROLE `+stand+` LOGIN`); err != nil {
		t.Fatal(err)
	}
	if run(up, stand); privs(stand) != "" {
		t.Fatalf("0204 left a LOGIN role holding %q, want nothing", privs(stand))
	}
}
