//go:build integration

package store

import (
	"context"
	"os"
	"path/filepath"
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
