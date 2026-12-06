//go:build integration

package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

type refLedger struct {
	t         *testing.T
	ctx       context.Context
	st        *Store
	q         *sqlcgen.Queries
	videoID   uuid.UUID
	masterKey string
}

// newRefLedger seeds one video that is in ipfs_public_reference_videos.
func newRefLedger(t *testing.T) *refLedger {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	st, err := New(ctx, dsn(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	l := &refLedger{t: t, ctx: ctx, st: st, q: st.Queries()}
	_, channelID := seedOwnerChannel(ctx, t, st, "ipfsref")
	if err := st.Pool.QueryRow(ctx, `INSERT INTO videos (channel_id, title, privacy, state, transcode_generation)
		VALUES ($1, 'ref', 'public', 'published', 1) RETURNING id`, channelID).Scan(&l.videoID); err != nil {
		t.Fatal(err)
	}
	l.masterKey = "streaming-playlists/" + l.videoID.String() + "/r1/master.m3u8"
	l.exec(`INSERT INTO streaming_playlists (video_id, master_key, state, format) VALUES ($1, $2, 'ready', 'cmaf')`, l.videoID, l.masterKey)
	// No FK to videos, so the user cascade does not reach the ledger.
	t.Cleanup(func() {
		_, _ = st.Pool.Exec(context.Background(), `DELETE FROM ipfs_reference_pins WHERE video_id = $1`, l.videoID)
	})
	return l
}

func (l *refLedger) exec(sql string, args ...any) {
	l.t.Helper()
	if _, err := l.st.Pool.Exec(l.ctx, sql, args...); err != nil {
		l.t.Fatal(err)
	}
}

func (l *refLedger) params(key string, chunk int32) sqlcgen.InsertReferencePinParams {
	return sqlcgen.InsertReferencePinParams{VideoID: l.videoID, MasterKey: key, Chunker: "size-" + strconv.Itoa(int(chunk)),
		ChunkSize: chunk, CidVersion: 1, RawLeaves: true, WrapWithDirectory: true}
}

func (l *refLedger) insert(key string, chunk int32) (sqlcgen.InsertReferencePinRow, error) {
	return l.q.InsertReferencePin(l.ctx, l.params(key, chunk))
}

func (l *refLedger) object(pin int64, oid, rel string) int64 {
	l.t.Helper()
	sum := strings.Repeat("0", 64)
	n, err := l.q.InsertReferenceObject(l.ctx, sqlcgen.InsertReferenceObjectParams{Oid: oid, PinID: pin,
		RelPath: rel, ObjectKey: l.masterKey, Size: 42, Sha256: &sum})
	if err != nil {
		l.t.Fatalf("insert object: %v", err)
	}
	return n
}

func (l *refLedger) approved(oid string) bool {
	l.t.Helper()
	_, err := l.q.ReferenceObjectApproval(l.ctx, oid)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		l.t.Fatal(err)
	}
	return err == nil
}

func (l *refLedger) set(id int64, from, to string) int64 {
	l.t.Helper()
	n, err := l.q.SetReferencePinState(l.ctx, sqlcgen.SetReferencePinStateParams{ID: id, FromState: from, ToState: to, ErrorCode: "e"})
	if err != nil {
		l.t.Fatalf("%s -> %s: %v", from, to, err)
	}
	return n
}

func (l *refLedger) root(id int64, cid string) int64 {
	l.t.Helper()
	n, err := l.q.RecordReferencePinRoot(l.ctx, sqlcgen.RecordReferencePinRootParams{ID: id, RootCid: cid})
	if err != nil {
		l.t.Fatal(err)
	}
	return n
}

func (l *refLedger) pinned(id int64, cid string) int64 {
	l.t.Helper()
	n, err := l.q.MarkReferencePinPinned(l.ctx, sqlcgen.MarkReferencePinPinnedParams{ID: id, RootCid: cid, Bytes: 42, Objects: 1})
	if err != nil {
		l.t.Fatal(err)
	}
	return n
}

// TestIPFSReferenceLedgerLifecycle walks one pin through every legal
// transition and proves the origin's approval follows both the pin state and
// the 0194 eligibility view.
func TestIPFSReferenceLedgerLifecycle(t *testing.T) {
	l := newRefLedger(t)
	pin, err := l.insert(l.masterKey, 1<<20)
	if err != nil || pin.State != "enrolling" || pin.Chunker != "size-1048576" {
		t.Fatalf("insert pin = %+v err=%v", pin, err)
	}
	if _, err := l.insert(l.masterKey, 1<<20); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("duplicate live insert err = %v, want ErrNoRows", err)
	}
	oid := "oid-" + uuid.NewString()
	if l.object(pin.ID, oid, "master.m3u8") != 1 || !l.approved(oid) {
		t.Fatal("an enrolling pin of an eligible video was not approved")
	}
	// Leaving the eligibility view revokes approval at once, before any sweep.
	l.exec(`UPDATE videos SET privacy = 'private' WHERE id = $1`, l.videoID)
	if l.approved(oid) {
		t.Fatal("approved an object of a video that left ipfs_public_reference_videos")
	}
	l.exec(`UPDATE videos SET privacy = 'public' WHERE id = $1`, l.videoID)

	// Pinning needs the root recorded first, exactly once, and the same root.
	if l.pinned(pin.ID, "bafyroot") != 0 {
		t.Fatal("pinned without a recorded root")
	}
	if l.set(pin.ID, "enrolling", "withdrawing") != 0 {
		t.Fatal("a rootless enrolment was moved to withdrawing")
	}
	if l.root(pin.ID, "bafyroot") != 1 || l.root(pin.ID, "bafyother") != 0 {
		t.Fatal("the root is not recorded exactly once")
	}
	// The crash window: a recorded root that never reached pinned is findable.
	stranded, err := l.q.ListEnrollingReferencePinsWithRoot(l.ctx, 10000)
	if err != nil || !containsPin(stranded, pin.ID) {
		t.Fatalf("enrolling-with-root not listed: err=%v", err)
	}
	if l.set(pin.ID, "enrolling", "failed") != 0 {
		t.Fatal("an enrolment with a root was failed instead of withdrawn")
	}
	if l.pinned(pin.ID, "bafyother") != 0 || l.pinned(pin.ID, "bafyroot") != 1 {
		t.Fatal("MarkReferencePinPinned did not require the recorded root")
	}
	lookup := sqlcgen.PinnedReferenceForVideoParams{VideoID: l.videoID, MasterKey: l.masterKey}
	if got, err := l.q.PinnedReferenceForVideo(l.ctx, lookup); err != nil || *got.RootCid != "bafyroot" {
		t.Fatalf("pinned lookup = %+v err=%v", got, err)
	}

	// Illegal transitions out of pinned are refused.
	for _, to := range []string{"withdrawn", "failed", "enrolling", "pinned"} {
		if l.set(pin.ID, "pinned", to) != 0 {
			t.Fatalf("pinned -> %s was applied", to)
		}
	}
	// A withdrawal in progress is refused by the origin and the API, and a failed
	// removal stays withdrawing (with its error) to be retried.
	if l.set(pin.ID, "pinned", "withdrawing") != 1 || l.approved(oid) {
		t.Fatal("a withdrawing pin is still approved")
	}
	if _, err := l.q.PinnedReferenceForVideo(l.ctx, lookup); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("withdrawing pin still offered for playback: %v", err)
	}
	if l.set(pin.ID, "withdrawing", "failed") != 0 || l.set(pin.ID, "withdrawing", "withdrawing") != 1 {
		t.Fatal("a failed removal did not stay withdrawing")
	}
	if l.set(pin.ID, "withdrawing", "withdrawn") != 1 || l.approved(oid) {
		t.Fatal("a withdrawn pin is still approved")
	}

	// Re-arm: the parameters given now, no root, and the old objects gone, so
	// a new oid for the same rel_path fits.
	again, err := l.insert(l.masterKey, 262144)
	if err != nil || again.ID != pin.ID || again.State != "enrolling" || again.ChunkSize != 262144 ||
		again.RootCid != nil || again.WithdrawnAt.Valid {
		t.Fatalf("re-arm = %+v err=%v", again, err)
	}
	if l.approved(oid) {
		t.Fatal("an object of the previous enrolment is approved after re-arm")
	}
	if l.object(pin.ID, "oid-"+uuid.NewString(), "master.m3u8") != 1 {
		t.Fatal("a new oid for the same rel_path was refused after re-arm")
	}
}

// TestIPFSReferenceLedgerGuards covers the failed state, the row CHECKs and
// object ownership.
func TestIPFSReferenceLedgerGuards(t *testing.T) {
	l := newRefLedger(t)
	a, err := l.insert(l.masterKey, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	b, err := l.insert(l.masterKey+".b", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	// A rootless enrolment may fail, and a failed row re-arms.
	if l.set(a.ID, "enrolling", "failed") != 1 {
		t.Fatal("enrolling -> failed refused")
	}
	if again, err := l.insert(l.masterKey, 1<<20); err != nil || again.ID != a.ID || again.State != "enrolling" {
		t.Fatalf("failed row not re-armed: %+v err=%v", again, err)
	}
	if l.set(a.ID, "enrolling", "withdrawn") != 0 {
		t.Fatal("enrolling -> withdrawn skipped withdrawing")
	}
	// An oid already owned by another pin is not taken over.
	oid := "oid-" + uuid.NewString()
	if l.object(a.ID, oid, "x") != 1 || l.object(b.ID, oid, "x") != 0 || l.object(a.ID, oid, "x") != 1 {
		t.Fatal("InsertReferenceObject ownership rule broken")
	}
	// The row CHECKs hold against any writer, not only these queries.
	for name, sql := range map[string]string{
		"failed with a root":        `UPDATE ipfs_reference_pins SET state='failed', root_cid='bafy' WHERE id=$1`,
		"failed after withdrawal":   `UPDATE ipfs_reference_pins SET state='failed', withdrawal_started_at=now() WHERE id=$1`,
		"pinned without a root":     `UPDATE ipfs_reference_pins SET state='pinned', enrolled_at=now() WHERE id=$1`,
		"withdrawing without start": `UPDATE ipfs_reference_pins SET state='withdrawing', root_cid='bafy' WHERE id=$1`,
		"withdrawn without finish":  `UPDATE ipfs_reference_pins SET state='withdrawn', root_cid='bafy', withdrawal_started_at=now() WHERE id=$1`,
		"chunker disagrees":         `UPDATE ipfs_reference_pins SET chunk_size=262144 WHERE id=$1`,
	} {
		if _, err := l.st.Pool.Exec(l.ctx, sql, b.ID); err == nil {
			t.Errorf("CHECK let through: %s", name)
		}
	}
}

// TestIPFSReferenceBudgetAdds: the daily counter adds, it never overwrites.
func TestIPFSReferenceBudgetAdds(t *testing.T) {
	l := newRefLedger(t)
	add := func(b int64) int64 {
		t.Helper()
		total, err := l.q.AddReferenceBudgetBytes(l.ctx, sqlcgen.AddReferenceBudgetBytesParams{Consumer: "enrolment", Bytes: b})
		if err != nil {
			t.Fatal(err)
		}
		return total
	}
	before := add(0)
	if add(10) != before+10 || add(5) != before+15 {
		t.Fatal("the budget upsert did not add")
	}
	today, err := l.q.ReferenceBudgetToday(l.ctx)
	if err != nil || len(today) == 0 || today[0].Consumer != "enrolment" || today[0].Bytes != before+15 {
		t.Fatalf("today = %+v err=%v, want enrolment first at %d", today, err, before+15)
	}
}

// TestMigration0200RoundTrip: down drops the three tables cleanly and up
// re-creates them, on a scratch database.
func TestMigration0200RoundTrip(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	conn := scratchDB(ctx, t, "ipfsref")
	var up0200 upMigration
	for _, m := range loadUpMigrations(t) {
		if m.version <= 200 {
			applyMigration(ctx, t, conn, m)
		}
		if m.version == 200 {
			up0200 = m
		}
	}
	tables := func() int {
		var n int
		if err := conn.QueryRow(ctx, `SELECT count(*) FROM pg_tables WHERE tablename LIKE 'ipfs_reference_%'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if tables() != 3 {
		t.Fatalf("tables after up = %d, want 3", tables())
	}
	down, err := os.ReadFile(filepath.Join("..", "..", "migrations", "0200_ipfs_reference_ledger.down.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, string(down)); err != nil || tables() != 0 {
		t.Fatalf("0200 down: err=%v tables=%d", err, tables())
	}
	applyMigration(ctx, t, conn, up0200)
	if tables() != 3 {
		t.Fatalf("tables after re-up = %d, want 3", tables())
	}
}

func containsPin(rows []sqlcgen.IpfsReferencePin, id int64) bool {
	for _, r := range rows {
		if r.ID == id {
			return true
		}
	}
	return false
}

// 0202: an object row may carry no hash (core records none for HLS objects);
// one that does is still held to the lower-case hex form, and approval hands
// the origin a nil hash for a row without one.
func TestIPFSReferenceObjectHashIsOptional(t *testing.T) {
	l := newRefLedger(t)
	pin, err := l.insert(l.masterKey, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	oid := "oid-" + uuid.NewString()
	n, err := l.q.InsertReferenceObject(l.ctx, sqlcgen.InsertReferenceObjectParams{Oid: oid, PinID: pin.ID,
		RelPath: "720p/seg_00000.ts", ObjectKey: l.masterKey, Size: 42})
	if err != nil || n != 1 {
		t.Fatalf("hashless insert = %d, %v", n, err)
	}
	row, err := l.q.ReferenceObjectApproval(l.ctx, oid)
	if err != nil || row.Sha256 != nil || row.Size != 42 {
		t.Fatalf("approval = %+v, %v; want a nil hash and the size", row, err)
	}
	bad := strings.Repeat("A", 64)
	if _, err := l.q.InsertReferenceObject(l.ctx, sqlcgen.InsertReferenceObjectParams{Oid: "oid-" + uuid.NewString(),
		PinID: pin.ID, RelPath: "720p/seg_00001.ts", ObjectKey: l.masterKey, Size: 42, Sha256: &bad}); err == nil {
		t.Fatal("an upper-case hash was accepted; the format CHECK must still hold when a hash is present")
	}
}

// Re-recording an object without a hash keeps the hash already recorded; one
// with a hash replaces it.
func TestIPFSReferenceObjectReRecordKeepsTheHash(t *testing.T) {
	l := newRefLedger(t)
	pin, err := l.insert(l.masterKey, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	oid := "oid-" + uuid.NewString()
	record := func(sum *string) {
		t.Helper()
		if n, err := l.q.InsertReferenceObject(l.ctx, sqlcgen.InsertReferenceObjectParams{Oid: oid, PinID: pin.ID,
			RelPath: "720p/seg_00000.ts", ObjectKey: l.masterKey, Size: 42, Sha256: sum}); err != nil || n != 1 {
			t.Fatalf("record = %d, %v", n, err)
		}
	}
	hash := func() *string {
		t.Helper()
		row, err := l.q.ReferenceObjectApproval(l.ctx, oid)
		if err != nil {
			t.Fatal(err)
		}
		return row.Sha256
	}
	first, second := strings.Repeat("1", 64), strings.Repeat("2", 64)
	record(&first)
	record(nil)
	if got := hash(); got == nil || *got != first {
		t.Fatalf("after a hashless re-record the hash is %v, want the recorded %s", got, first)
	}
	record(&second)
	if got := hash(); got == nil || *got != second {
		t.Fatalf("after a re-record with a hash it is %v, want %s", got, second)
	}
}

// scratchDB connects to a fresh, uniquely named database that is dropped when
// the test ends.
func scratchDB(ctx context.Context, t *testing.T, tag string) *pgx.Conn {
	t.Helper()
	base := dsn(t)
	rnd := make([]byte, 6)
	_, _ = rand.Read(rnd)
	tempDB := "vidra_migtest_" + tag + "_" + hex.EncodeToString(rnd)
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	if _, err := admin.Exec(ctx, `CREATE DATABASE `+pgx.Identifier{tempDB}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), `DROP DATABASE IF EXISTS `+pgx.Identifier{tempDB}.Sanitize()+` WITH (FORCE)`)
	})
	u, _ := url.Parse(base)
	u.Path = "/" + tempDB
	conn, err := pgx.Connect(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

// TestMigration0202RoundTrip: down deletes the rows that carry no hash (there
// is none to restore) and keeps the rest; up relaxes NOT NULL again.
func TestMigration0202RoundTrip(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	conn := scratchDB(ctx, t, "refhash")
	var up0202 upMigration
	for _, m := range loadUpMigrations(t) {
		if m.version <= 202 {
			applyMigration(ctx, t, conn, m)
		}
		if m.version == 202 {
			up0202 = m
		}
	}
	exec := func(sql string, args ...any) error { _, err := conn.Exec(ctx, sql, args...); return err }
	var pin int64
	if err := conn.QueryRow(ctx, `INSERT INTO ipfs_reference_pins (video_id, master_key, chunker, chunk_size,
		cid_version, raw_leaves, wrap_with_directory) VALUES ($1, 'k/master.m3u8', 'size-1048576', 1048576, 1, true, true)
		RETURNING id`, uuid.New()).Scan(&pin); err != nil {
		t.Fatal(err)
	}
	if err := exec(`INSERT INTO ipfs_reference_objects (oid, pin_id, rel_path, object_key, size, sha256) VALUES
		('a', $1, 'master.m3u8', 'k/master.m3u8', 1, NULL), ('b', $1, 'x.ts', 'k/x.ts', 1, $2)`, pin, strings.Repeat("0", 64)); err != nil {
		t.Fatalf("insert under 0202: %v", err)
	}
	down, err := os.ReadFile(filepath.Join("..", "..", "migrations", "0202_ipfs_reference_object_hash_optional.down.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if err := exec(string(down)); err != nil {
		t.Fatalf("0202 down: %v", err)
	}
	var oids string
	if err := conn.QueryRow(ctx, `SELECT string_agg(oid, ',' ORDER BY oid) FROM ipfs_reference_objects`).Scan(&oids); err != nil || oids != "b" {
		t.Fatalf("after down: oids %q err=%v, want only the hashed row b", oids, err)
	}
	if err := exec(`INSERT INTO ipfs_reference_objects (oid, pin_id, rel_path, object_key, size) VALUES ('c', $1, 'c.ts', 'k/c.ts', 1)`, pin); err == nil {
		t.Fatal("after down a row without a hash was accepted; NOT NULL was not restored")
	}
	applyMigration(ctx, t, conn, up0202)
	if err := exec(`INSERT INTO ipfs_reference_objects (oid, pin_id, rel_path, object_key, size) VALUES ('c', $1, 'c.ts', 'k/c.ts', 1)`, pin); err != nil {
		t.Fatalf("after re-up: %v", err)
	}
}

// TestReferenceMasterKeyLiveElsewhere: a master key held by another video's
// enrolling, pinned or withdrawing row is in use; this video's own row, and
// another video's failed or withdrawn row, are not.
func TestReferenceMasterKeyLiveElsewhere(t *testing.T) {
	l := newRefLedger(t)
	inUse := func(video uuid.UUID) bool {
		t.Helper()
		got, err := l.q.ReferenceMasterKeyLiveElsewhere(l.ctx, sqlcgen.ReferenceMasterKeyLiveElsewhereParams{
			MasterKey: l.masterKey, VideoID: video})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	other := uuid.New()
	if inUse(other) {
		t.Fatal("a master key with no ledger row is in use")
	}
	pin, err := l.insert(l.masterKey, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if inUse(l.videoID) {
		t.Fatal("the video's own row counts as another video's")
	}
	if !inUse(other) {
		t.Fatal("an enrolling row of another video does not hold the master key")
	}
	if l.set(pin.ID, "enrolling", "failed") != 1 {
		t.Fatal("fixture: enrolling -> failed did not move")
	}
	if inUse(other) {
		t.Fatal("a failed row holds the master key")
	}
}

// TestCountReferencePinsByState: the database is shared, so assert one pin's deltas.
func TestCountReferencePinsByState(t *testing.T) {
	l := newRefLedger(t)
	count := func() (map[string]int64, error) {
		rows, err := l.q.CountReferencePinsByState(l.ctx, []string{"e"}) // set() records code "e"
		out := map[string]int64{}
		for _, r := range rows {
			out[r.State+map[bool]string{true: "/permanent"}[r.Permanent]] += r.Pins
		}
		return out, err
	}
	before, err := count()
	pin, err2 := l.insert(l.masterKey, 262144)
	if err != nil || err2 != nil {
		t.Fatal(err, err2)
	}
	l.set(pin.ID, "enrolling", "failed")
	if got, err := count(); err != nil || got["enrolling"] != before["enrolling"] || got["failed/permanent"] != before["failed/permanent"]+1 || got["failed"] != before["failed"] {
		t.Fatalf("after enrol+fail: %v (err %v), before %v", got, err, before)
	}
}
