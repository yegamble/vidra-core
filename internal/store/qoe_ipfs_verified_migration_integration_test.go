//go:build integration

package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// TestMigration0199QoEIPFSVerifiedRoundTrip: 0199 widens the qoe_events
// delivery_source CHECK to 'ipfs-verified'. Two rollback properties are pinned:
// a pre-0199 binary's writes still land on the widened schema, and the down
// migration does not fail on rows that already carry the new value — it remaps
// them to 'api-proxy', what a pre-0199 classifier records for the same URL.
func TestMigration0199QoEIPFSVerifiedRoundTrip(t *testing.T) {
	base := os.Getenv("DATABASE_URL")
	if base == "" {
		t.Skip("DATABASE_URL not set; skipping integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	rnd := make([]byte, 6)
	_, _ = rand.Read(rnd)
	tempDB := "vidra_migtest_qoe_" + hex.EncodeToString(rnd)
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer admin.Close(ctx)
	if _, err := admin.Exec(ctx, `CREATE DATABASE `+pgx.Identifier{tempDB}.Sanitize()); err != nil {
		t.Fatalf("create temp db: %v", err)
	}
	defer func() {
		_, _ = admin.Exec(context.Background(), `DROP DATABASE IF EXISTS `+pgx.Identifier{tempDB}.Sanitize()+` WITH (FORCE)`)
	}()
	u, _ := url.Parse(base)
	u.Path = "/" + tempDB
	conn, err := pgx.Connect(ctx, u.String())
	if err != nil {
		t.Fatalf("connect temp db: %v", err)
	}
	defer conn.Close(ctx)

	for _, m := range loadUpMigrations(t) {
		if m.version <= 199 {
			applyMigration(ctx, t, conn, m)
		}
	}
	insert := func(source string) error {
		_, err := conn.Exec(ctx, `INSERT INTO qoe_events (event_type, delivery_source, engine, packaging_format, ttff_ms)
			VALUES ('playback.start', $1, 'hls-js', 'cmaf', 420)`, source)
		return err
	}
	count := func(source string) int {
		t.Helper()
		var n int
		if err := conn.QueryRow(ctx, `SELECT count(*) FROM qoe_events WHERE delivery_source = $1`, source).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", source, err)
		}
		return n
	}

	// UP: the new value is accepted, and every pre-0199 value still is.
	for _, s := range []string{"ipfs-verified", "api-proxy", "presigned", "cdn", "ipfs-gateway", "origin-live", "other"} {
		if err := insert(s); err != nil {
			t.Fatalf("insert %q after 0199 up: %v", s, err)
		}
	}
	if err := insert("not-a-source"); err == nil {
		t.Fatal("the widened CHECK accepted an unknown source")
	}

	// DOWN with an 'ipfs-verified' row present must succeed and remap it.
	down, err := os.ReadFile(filepath.Join("..", "..", "migrations", "0199_qoe_source_ipfs_verified.down.sql"))
	if err != nil {
		t.Fatalf("read down: %v", err)
	}
	if _, err := conn.Exec(ctx, string(down)); err != nil {
		t.Fatalf("0199 down with an ipfs-verified row present: %v", err)
	}
	if n := count("ipfs-verified"); n != 0 {
		t.Errorf("ipfs-verified rows after down = %d, want 0", n)
	}
	if n := count("api-proxy"); n != 2 {
		t.Errorf("api-proxy rows after down = %d, want 2 (one original, one remapped)", n)
	}
	if err := insert("ipfs-verified"); err == nil {
		t.Error("the narrowed CHECK still accepts ipfs-verified after down")
	}
}
