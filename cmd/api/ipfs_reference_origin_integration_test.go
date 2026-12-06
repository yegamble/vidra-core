//go:build integration

package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/config"
	"github.com/vidra/vidra-core/internal/instancesettings"
	"github.com/vidra/vidra-core/internal/ipfsreference"
	"github.com/vidra/vidra-core/internal/ipfsreference/origin"
	"github.com/vidra/vidra-core/internal/settingsversion"
	"github.com/vidra/vidra-core/internal/storage"
	"github.com/vidra/vidra-core/internal/store"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// originFixture is one running origin (the subcommand's own wiring, against
// Postgres and local storage) plus the database it reads.
type originFixture struct {
	t     *testing.T
	ctx   context.Context
	st    *store.Store // seeds and inspects the database
	serve *store.Store // what the origin runs on: st, or a restricted role
	blobs *storage.Local
	base  string
}

// referencedVideo is an eligible video with one enrolled, pinned object.
type referencedVideo struct {
	id    uuid.UUID
	pin   int64
	oid   string
	body  []byte
	owner uuid.UUID
}

func startOriginFixture(t *testing.T) *originFixture {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set; skipping ipfs-reference-origin integration test")
	}
	return startOriginFixtureAs(t, dsn, dsn)
}

// startOriginFixtureAs seeds through adminDSN and runs the origin connected
// through originDSN, which may be a less privileged role than the seeder.
func startOriginFixtureAs(t *testing.T, adminDSN, originDSN string) *originFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	st, err := store.New(ctx, adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	serve := st
	if originDSN != adminDSN {
		if serve, err = store.New(ctx, originDSN); err != nil {
			t.Fatal(err)
		}
	}
	blobs, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	settings, _, err := originSettings(ctx, serve.Queries())
	if err != nil {
		t.Fatal(err)
	}
	f := &originFixture{t: t, ctx: ctx, st: st, serve: serve, blobs: blobs}
	listening := make(chan string, 1)
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- originServer{
			handler: newReferenceOriginHandler(serve.Queries(), blobs, settingsLimits{settings}), sink: ledgerSink{serve.Queries()},
			flushEvery: time.Second, retryEvery: 100 * time.Millisecond,
			listen: func() (net.Listener, error) {
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				if err == nil {
					listening <- "http://" + ln.Addr().String()
				}
				return ln, err
			},
		}.run(runCtx)
	}()
	select {
	case f.base = <-listening:
	case err := <-done:
		t.Fatalf("origin exited before listening: %v", err)
	}
	t.Cleanup(func() {
		stop()
		if err := <-done; err != nil {
			t.Errorf("origin run: %v", err)
		}
		if serve != st {
			serve.Close()
		}
		st.Close()
		cancel()
	})
	return f
}

func (f *originFixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.st.Pool.Exec(f.ctx, sql, args...); err != nil {
		f.t.Fatal(err)
	}
}

// video seeds an eligible video (public, published, ready generation 1) and a
// pinned ledger row naming one stored object.
func (f *originFixture) video() *referencedVideo {
	f.t.Helper()
	v := &referencedVideo{body: []byte("segment bytes " + uuid.NewString())}
	suffix := uuid.NewString()[:8]
	var channel uuid.UUID
	if err := f.st.Pool.QueryRow(f.ctx, `INSERT INTO users (username, email, password_hash) VALUES ($1, $1 || '@example.test', 'x') RETURNING id`,
		"ipfsorigin-"+suffix).Scan(&v.owner); err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() {
		_, _ = f.st.Pool.Exec(context.Background(), `DELETE FROM ipfs_reference_pins WHERE video_id = $1`, v.id)
		_, _ = f.st.Pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, v.owner)
	})
	if err := f.st.Pool.QueryRow(f.ctx, `INSERT INTO channels (owner_id, handle, display_name) VALUES ($1, $2, 'T') RETURNING id`,
		v.owner, "ipfsorigin_"+suffix).Scan(&channel); err != nil {
		f.t.Fatal(err)
	}
	if err := f.st.Pool.QueryRow(f.ctx, `INSERT INTO videos (channel_id, title, privacy, state, transcode_generation)
		VALUES ($1, 'ref', 'public', 'published', 1) RETURNING id`, channel).Scan(&v.id); err != nil {
		f.t.Fatal(err)
	}
	master := "streaming-playlists/" + v.id.String() + "/r1/master.m3u8"
	f.exec(`INSERT INTO streaming_playlists (video_id, master_key, state, format) VALUES ($1, $2, 'ready', 'cmaf')`, v.id, master)

	q := f.st.Queries()
	pin, err := q.InsertReferencePin(f.ctx, sqlcgen.InsertReferencePinParams{VideoID: v.id, MasterKey: master,
		Chunker: ipfsreference.Chunker, ChunkSize: ipfsreference.ChunkSize, CidVersion: ipfsreference.CIDVersion,
		RawLeaves: ipfsreference.RawLeaves, WrapWithDirectory: ipfsreference.WrapWithDirectory})
	if err != nil {
		f.t.Fatal(err)
	}
	v.pin = pin.ID
	key := "streaming-playlists/" + v.id.String() + "/r1/720p/seg-1.m4s"
	if _, err := f.blobs.Put(f.ctx, key, strings.NewReader(string(v.body))); err != nil {
		f.t.Fatal(err)
	}
	if v.oid, err = ipfsreference.OID(v.id.String(), master, "720p/seg-1.m4s", int64(len(v.body))); err != nil {
		f.t.Fatal(err)
	}
	if n, err := q.InsertReferenceObject(f.ctx, sqlcgen.InsertReferenceObjectParams{Oid: v.oid, PinID: pin.ID,
		RelPath: "720p/seg-1.m4s", ObjectKey: key, Size: int64(len(v.body))}); err != nil || n != 1 { // no hash on record, as for HLS objects (0202)
		f.t.Fatalf("insert object: n=%d err=%v", n, err)
	}
	if n, err := q.RecordReferencePinRoot(f.ctx, sqlcgen.RecordReferencePinRootParams{ID: pin.ID, RootCid: "bafyroot"}); err != nil || n != 1 {
		f.t.Fatalf("record root: n=%d err=%v", n, err)
	}
	if n, err := q.MarkReferencePinPinned(f.ctx, sqlcgen.MarkReferencePinPinnedParams{ID: pin.ID, RootCid: "bafyroot",
		Bytes: int64(len(v.body)), Objects: 1}); err != nil || n != 1 {
		f.t.Fatalf("mark pinned: n=%d err=%v", n, err)
	}
	return v
}

// gatewayBytesToday reads today's gateway counter through the seeding role.
func (f *originFixture) gatewayBytesToday() int64 {
	var n int64
	_ = f.st.Pool.QueryRow(f.ctx, `SELECT COALESCE(sum(bytes), 0) FROM ipfs_reference_budget_days
		WHERE day = (now() AT TIME ZONE 'UTC')::date AND consumer = 'gateway'`).Scan(&n)
	return n
}

func (f *originFixture) get(video uuid.UUID, oid string) (int, []byte) {
	f.t.Helper()
	res, err := http.Get(f.base + "/v1/references/" + video.String() + "/" + oid)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, b
}

// served asserts v is served now, which also fills the approval cache, so the
// revocation below has to outlive a cached positive answer.
func (f *originFixture) served(v *referencedVideo) {
	f.t.Helper()
	if code, b := f.get(v.id, v.oid); code != http.StatusOK || string(b) != string(v.body) {
		f.t.Fatalf("eligible object: %d %q", code, b)
	}
}

// refusedWithinTTL polls until the object 404s, failing if that takes longer
// than the approval cache's bound (plus one second for polling on a slow runner).
func (f *originFixture) refusedWithinTTL(v *referencedVideo, changed time.Time) {
	f.t.Helper()
	deadline := changed.Add(origin.MaxApprovalTTL + time.Second)
	for {
		code, _ := f.get(v.id, v.oid)
		if code == http.StatusNotFound {
			return
		}
		if code != http.StatusOK {
			f.t.Fatalf("unexpected status %d while waiting for the refusal", code)
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("still served %s after the change; the bound is %s", time.Since(changed), origin.MaxApprovalTTL)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// TestIPFSReferenceOriginStopsServingRevokedVideos runs the real origin against
// Postgres: a video that goes private, is deleted or is blocked, and a ledger
// row that is withdrawn, stops being served within the approval TTL.
func TestIPFSReferenceOriginStopsServingRevokedVideos(t *testing.T) {
	f := startOriginFixture(t)
	revocations := map[string]func(v *referencedVideo){
		"private": func(v *referencedVideo) { f.exec(`UPDATE videos SET privacy = 'private' WHERE id = $1`, v.id) },
		"deleted": func(v *referencedVideo) { f.exec(`DELETE FROM videos WHERE id = $1`, v.id) },
		"blocked": func(v *referencedVideo) {
			f.exec(`INSERT INTO video_blocks (video_id, reason) VALUES ($1, 'test')`, v.id)
		},
		"withdrawn": func(v *referencedVideo) {
			n, err := f.st.Queries().SetReferencePinState(f.ctx, sqlcgen.SetReferencePinStateParams{ID: v.pin,
				FromState: "pinned", ToState: "withdrawing", ErrorCode: ""})
			if err != nil || n != 1 {
				t.Fatalf("withdraw: n=%d err=%v", n, err)
			}
		},
	}
	videos := map[string]*referencedVideo{}
	for name := range revocations {
		videos[name] = f.video()
		f.served(videos[name])
	}
	changed := time.Now()
	for name, revoke := range revocations {
		revoke(videos[name])
	}
	for name := range revocations {
		f.refusedWithinTTL(videos[name], changed)
	}
}

// One oid never answers for two videos: a second pin cannot take it over, and
// a URL naming any video but the owning pin's is refused.
func TestIPFSReferenceOriginOIDBelongsToOnePin(t *testing.T) {
	f := startOriginFixture(t)
	a, b := f.video(), f.video()
	n, err := f.st.Queries().InsertReferenceObject(f.ctx, sqlcgen.InsertReferenceObjectParams{Oid: a.oid, PinID: b.pin,
		RelPath: "720p/other.m4s", ObjectKey: "streaming-playlists/x/r1/other.m4s", Size: 1})
	if err != nil || n != 0 {
		t.Fatalf("second pin took the oid over: n=%d err=%v", n, err)
	}
	f.served(a)
	if code, _ := f.get(b.id, a.oid); code != http.StatusNotFound {
		t.Fatalf("oid served under another video's URL: %d", code)
	}
}

// An admin change made by another process reaches the origin's limits through
// the settings version poller, without a restart.
func TestIPFSReferenceOriginRereadsLimits(t *testing.T) {
	f := startOriginFixture(t)
	q := f.st.Queries()
	settings, poller, err := originSettings(f.ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if err := poller.Prime(f.ctx); err != nil {
		t.Fatal(err)
	}
	admin := instancesettings.NewService(q, instancesettings.Defaults{}, instancesettings.WithVersionBump(settingsversion.BumpFunc(q)))
	if err := admin.Load(f.ctx); err != nil {
		t.Fatal(err)
	}
	owner := f.video().owner
	key := instancesettings.KeyIPFSReferenceGatewayBytesPerSecond
	t.Cleanup(func() {
		_ = admin.Apply(context.Background(), map[string]instancesettings.Update{key: {Delete: true}}, owner)
	})
	if err := admin.Apply(f.ctx, map[string]instancesettings.Update{key: {Value: "250000"}}, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := poller.Tick(f.ctx); err != nil {
		t.Fatal(err)
	}
	if _, rate := (settingsLimits{settings}).ReferenceLimits(); rate != 250000 {
		t.Fatalf("gateway ceiling after an admin change = %d, want 250000", rate)
	}
}

// Bytes served are in today's budget once the origin has flushed.
func TestIPFSReferenceOriginFlushesBudget(t *testing.T) {
	f := startOriginFixture(t)
	read := f.gatewayBytesToday
	v := f.video()
	before := read()
	f.served(v)
	deadline := time.Now().Add(5 * time.Second)
	for read()-before < int64(len(v.body)) {
		if time.Now().After(deadline) {
			t.Fatalf("gateway budget grew by %d, want at least %d", read()-before, len(v.body))
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// The subcommand starts and serves with only the origin's own variables set,
// and asks for no other: no signing key, encryption keys, mail, OAuth or Redis.
// It connects as a member of its group role, the only login it accepts.
func TestIPFSReferenceOriginStartsWithOnlyItsVariables(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set; skipping ipfs-reference-origin integration test")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	env := map[string]string{"DATABASE_URL": originMemberDSN(t, dsn), "IPFS_REFERENCE_ORIGIN_ADDR": addr,
		"STORAGE_BACKEND": "local", "STORAGE_LOCAL_ROOT": t.TempDir(), "LOG_LEVEL": "error"}
	var mu sync.Mutex
	asked := map[string]bool{}
	lookup := func(k string) (string, bool) {
		mu.Lock()
		asked[k] = true
		mu.Unlock()
		v, ok := env[k]
		return v, ok
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runIPFSReferenceOriginWith(ctx, lookup) }()
	url := "http://" + addr + "/v1/references/" + uuid.NewString() + "/" + strings.Repeat("0", 64)
	deadline := time.Now().Add(20 * time.Second)
	for {
		res, err := http.Get(url)
		if err == nil {
			_ = res.Body.Close()
			if res.StatusCode != http.StatusNotFound {
				t.Fatalf("unknown oid: %d, want 404", res.StatusCode)
			}
			break
		}
		select {
		case err := <-done:
			t.Fatalf("origin exited before serving: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("origin never served: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("run: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	for k := range asked {
		if !slices.Contains(config.IPFSReferenceOriginKeys, k) {
			t.Errorf("the origin read %s", k)
		}
	}
}
