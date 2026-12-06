package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vidra/vidra-core/internal/config"
	"github.com/vidra/vidra-core/internal/ipfsreference/origin"
	"github.com/vidra/vidra-core/internal/storage"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// The subcommand refuses an unset, wildcard, hostname or public bind before it
// opens the database: the origin serves the bucket to whoever reaches it.
func TestRunIPFSReferenceOriginRefusesPublicBind(t *testing.T) {
	for _, addr := range []string{"", ":8785", "0.0.0.0:8785", "[::]:8785", "203.0.113.7:8785",
		"ipfs-reference-origin:8785", "example.com:8785", "10.0.0.5", "[fe80::1%eth0]:8785", "10.0.0.5:0"} {
		t.Run(addr, func(t *testing.T) {
			t.Setenv("VIDRA_ENV", "development")
			// Unreachable on purpose: a refusal must come before any connection.
			t.Setenv("DATABASE_URL", "postgres://nobody@127.0.0.1:1/none?sslmode=disable")
			t.Setenv("IPFS_REFERENCE_ORIGIN_ADDR", addr)
			err := runIPFSReferenceOrigin(nil)
			if err == nil || !strings.Contains(err.Error(), "IPFS_REFERENCE_ORIGIN_ADDR") {
				t.Fatalf("addr %q: err = %v, want a refusal naming IPFS_REFERENCE_ORIGIN_ADDR", addr, err)
			}
		})
	}
	for _, addr := range []string{"10.1.2.3:8785", "172.30.0.10:8785", "192.168.4.4:8785", "127.0.0.1:8785", "[fd00::1]:8785"} {
		if err := config.CheckPrivateBindAddr(addr); err != nil {
			t.Errorf("private addr %q refused: %v", addr, err)
		}
	}
	if err := runIPFSReferenceOrigin([]string{"--addr"}); err == nil {
		t.Fatal("positional arguments were accepted")
	}
}

type fakeLedger struct {
	err   error
	row   sqlcgen.ReferenceObjectApprovalRow
	fails atomic.Int32 // AddReferenceOriginBudgetBytes fails while > 0
	mu    sync.Mutex
	added map[string]int64
	calls int
}

func (f *fakeLedger) ReferenceObjectApproval(context.Context, string) (sqlcgen.ReferenceObjectApprovalRow, error) {
	return f.row, f.err
}

func (f *fakeLedger) AddReferenceOriginBudgetBytes(_ context.Context, a sqlcgen.AddReferenceOriginBudgetBytesParams) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.fails.Add(-1) >= 0 {
		return 0, errors.New("database down")
	}
	if f.added == nil {
		f.added = map[string]int64{}
	}
	f.added[a.Consumer] += a.Bytes
	return f.added[a.Consumer], nil
}

func TestIPFSReferenceOriginNoLedgerRowIsNotApproved(t *testing.T) {
	_, ok, err := ledgerApprover{&fakeLedger{err: pgx.ErrNoRows}}.Approve(context.Background(), "x")
	if ok || err != nil {
		t.Fatalf("no rows: ok=%v err=%v, want not approved and no error (404, not 503)", ok, err)
	}
	if _, ok, err = (ledgerApprover{&fakeLedger{err: errors.New("boom")}}).Approve(context.Background(), "x"); ok || err == nil {
		t.Fatalf("failed lookup: ok=%v err=%v, want an error", ok, err)
	}
	// No hash on record (0202) reaches the handler as "": size-only checking.
	o, ok, err := ledgerApprover{&fakeLedger{row: sqlcgen.ReferenceObjectApprovalRow{State: "pinned", Size: 3}}}.Approve(context.Background(), "x")
	if !ok || err != nil || o.SHA256 != "" {
		t.Fatalf("hashless row: %+v ok=%v err=%v", o, ok, err)
	}
}

type fixedLimits struct{}

func (fixedLimits) ReferenceLimits() (int64, int64) { return 0, 0 }

// seedLocal writes one object into a local backend and returns the ledger row
// that approves it as a pinned object of video.
func seedLocal(t *testing.T, body []byte) (*storage.Local, sqlcgen.ReferenceObjectApprovalRow) {
	t.Helper()
	blobs, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	key := "streaming-playlists/v/r1/720p/seg-1.m4s"
	if _, err := blobs.Put(context.Background(), key, strings.NewReader(string(body))); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	row := sqlcgen.ReferenceObjectApprovalRow{ObjectKey: key, Size: int64(len(body)), Sha256: ptr(hex.EncodeToString(sum[:])), State: "pinned"}
	return blobs, row
}

const testVideo = "0b7e2f4c-1d2a-4c3b-9e8f-1a2b3c4d5e6f"

func originGet(t *testing.T, base, rng string) (*http.Response, []byte) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, base+"/v1/references/"+testVideo+"/"+strings.Repeat("a", 64), nil)
	if rng != "" {
		req.Header.Set("Range", rng)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	return res, b
}

// The handler over a real local backend: a full read returns the object's bytes
// (sha256 checked by the handler against the ledger), a range returns exactly
// that slice.
func TestIPFSReferenceOriginLocalStorage(t *testing.T) {
	body := make([]byte, 300_000)
	for i := range body {
		body[i] = byte(i * 7)
	}
	blobs, row := seedLocal(t, body)
	row.VideoID = uuid.MustParse(testVideo)
	h := newReferenceOriginHandler(&fakeLedger{row: row}, blobs, fixedLimits{})
	srv := httptest.NewServer(h)
	defer srv.Close()

	res, got := originGet(t, srv.URL, "")
	if res.StatusCode != http.StatusOK || sha256.Sum256(got) != sha256.Sum256(body) {
		t.Fatalf("full read: %d, %d bytes", res.StatusCode, len(got))
	}
	res, got = originGet(t, srv.URL, "bytes=1000-1999")
	if res.StatusCode != http.StatusPartialContent || string(got) != string(body[1000:2000]) {
		t.Fatalf("range read: %d, %d bytes", res.StatusCode, len(got))
	}
	// An object rewritten under the same key is no longer the approved one.
	if err := os.WriteFile(storagePath(t, blobs, row.ObjectKey), body[:10], 0o600); err != nil {
		t.Fatal(err)
	}
	if res, _ = originGet(t, srv.URL, "bytes=0-4"); res.StatusCode != http.StatusBadGateway {
		t.Fatalf("resized object served: %d", res.StatusCode)
	}
}

func storagePath(t *testing.T, b *storage.Local, key string) string {
	t.Helper()
	p, err := b.Path(key)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// An S3-compatible store that answers with a redirect is a failed read: the
// client never follows it, so the redirect target sees no request at all. That
// holds for the primary endpoint and for a configured read endpoint, which is
// the one ranged reads use.
func TestIPFSReferenceOriginS3FollowsNoRedirect(t *testing.T) {
	var followed, primaryHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		followed.Add(1)
		_, _ = w.Write([]byte("not the bucket"))
	}))
	defer target.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusFound)
	}))
	defer redirector.Close()
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		primaryHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer primary.Close()
	host := func(s *httptest.Server) string { return strings.TrimPrefix(s.URL, "http://") }
	for name, cfg := range map[string]storage.S3Config{
		"endpoint":      {Endpoint: host(redirector)},
		"read endpoint": {Endpoint: host(primary), ReadEndpoint: host(redirector)},
	} {
		cfg.Bucket, cfg.AccessKey, cfg.SecretKey, cfg.Region, cfg.ForcePathStyle = "media", "k", "s", "us-east-1", true
		s3b, err := storage.NewS3(cfg)
		if err != nil {
			t.Fatal(err)
		}
		for _, start := range []int64{0, 4096} {
			if rc, _, err := (blobRanges{s3b}).ReadRange(context.Background(), "a/b.m4s", start, 10); err == nil {
				_ = rc.Close()
				t.Fatalf("%s: a redirected read at %d succeeded", name, start)
			}
		}
	}
	if n := followed.Load(); n != 0 {
		t.Fatalf("the redirect target received %d requests", n)
	}
	if n := primaryHits.Load(); n != 0 {
		t.Fatalf("with a read endpoint configured, the primary endpoint received %d reads", n)
	}
}

// Nothing is served until the first budget flush succeeds (the daily cap must
// start from today's real total), and the counts still pending at shutdown are
// flushed.
func TestIPFSReferenceOriginServesOnlyAfterFirstFlush(t *testing.T) {
	body := []byte("a block of video")
	blobs, row := seedLocal(t, body)
	row.VideoID = uuid.MustParse(testVideo)
	led := &fakeLedger{row: row}
	led.fails.Store(2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	listening := make(chan string, 1)
	srv := originServer{
		handler: newReferenceOriginHandler(led, blobs, fixedLimits{}), sink: ledgerSink{led},
		flushEvery: time.Hour, retryEvery: 10 * time.Millisecond,
		listen: func() (net.Listener, error) {
			led.mu.Lock()
			calls := led.calls
			led.mu.Unlock()
			if calls < 3 {
				t.Errorf("listening after %d flush attempts; the first two failed", calls)
			}
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err == nil {
				listening <- "http://" + ln.Addr().String()
			}
			return ln, err
		},
	}
	done := make(chan error, 1)
	go func() { done <- srv.run(ctx) }()
	base := <-listening
	if res, got := originGet(t, base, ""); res.StatusCode != http.StatusOK || string(got) != string(body) {
		t.Fatalf("read: %d %q", res.StatusCode, got)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("run: %v", err)
	}
	led.mu.Lock()
	defer led.mu.Unlock()
	if led.added[origin.ConsumerGateway] != int64(len(body)) {
		t.Fatalf("gateway bytes flushed at shutdown = %d, want %d", led.added[origin.ConsumerGateway], len(body))
	}
}

func TestIPFSReferenceOriginServerTimeouts(t *testing.T) {
	s := newOriginHTTPServer(http.NotFoundHandler())
	if s.ReadHeaderTimeout <= 0 || s.ReadTimeout <= 0 || s.WriteTimeout <= origin.DefaultReadTimeout ||
		s.IdleTimeout <= 0 || s.MaxHeaderBytes <= 0 {
		t.Fatalf("unset server limits: %+v", s)
	}
}

func ptr[T any](v T) *T { return &v }

// roleRow answers checkOriginDatabaseRole's query: the user and why it is refused.
type roleRow struct{ why *string }

func (r roleRow) QueryRow(context.Context, string, ...any) pgx.Row { return r }
func (r roleRow) Scan(d ...any) error {
	*d[0].(*string), *d[1].(**string) = "vidra", r.why
	return nil
}

func TestCheckOriginDatabaseRoleRefusesBroadCredentials(t *testing.T) {
	if err := checkOriginDatabaseRole(context.Background(), roleRow{}); err != nil {
		t.Fatalf("a member of the group role was refused: %v", err)
	}
	why := "can read the users table"
	err := checkOriginDatabaseRole(context.Background(), roleRow{&why})
	if err == nil || !strings.Contains(err.Error(), `"vidra" `+why) || !strings.Contains(err.Error(), "member of "+originGroupRole) {
		t.Fatalf("broad credential: err=%v, want a refusal naming the user, the reason and %s", err, originGroupRole)
	}
}
