package origin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vidra/vidra-core/internal/instancesettings"
	"github.com/vidra/vidra-core/internal/ipfsreference"
)

const (
	video     = "0b9b4c6e-2f1a-4d3e-9c8b-7a6f5e4d3c2b"
	otherVid  = "1c8a3b5d-3e2f-4a1b-8d7c-6b5a4f3e2d1c"
	oid       = "5eeabbebf826f4123e00afe1094351fb26a238c58750f999533a282ba86df270"
	objectKey = "streaming-playlists/secret-bucket-prefix/seg-0001.m4s"
	route     = "/v1/references/" + video + "/" + oid
	block     = ipfsreference.ChunkSize
)

type fakeApprover struct {
	mu    sync.Mutex
	rows  map[string]Object
	err   error
	calls int
}

func (f *fakeApprover) Approve(_ context.Context, id string) (Object, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return Object{}, false, f.err
	}
	o, ok := f.rows[id]
	return o, ok, nil
}

func (f *fakeApprover) set(id string, o *Object) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if o == nil {
		delete(f.rows, id)
	} else {
		f.rows[id] = *o
	}
}

func (f *fakeApprover) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

type fakeStorage struct {
	objects map[string][]byte
	err     error
	short   bool
	size    int64 // when non-zero, the total size the bucket reports instead of the real one
	mu      sync.Mutex
	reads   int
	during  func(ctx context.Context) error // runs inside the read
}

func (f *fakeStorage) ReadRange(ctx context.Context, key string, start, length int64) (io.ReadCloser, int64, error) {
	f.mu.Lock()
	f.reads++
	f.mu.Unlock()
	if f.during != nil {
		if err := f.during(ctx); err != nil {
			return nil, 0, err
		}
	}
	if f.err != nil {
		return nil, 0, f.err
	}
	all := f.objects[key]
	b := all[start : start+length]
	if f.short {
		b = b[:len(b)-1]
	}
	total := int64(len(all))
	if f.size != 0 {
		total = f.size
	}
	return io.NopCloser(bytes.NewReader(b)), total, nil
}

type fixedLimits struct{ daily, rate int64 }

func (l fixedLimits) ReferenceLimits() (int64, int64) { return l.daily, l.rate }

type fakeSink struct {
	totals map[string]int64
	err    error
}

func (s *fakeSink) AddBudgetBytes(_ context.Context, consumer string, n int64) (int64, error) {
	if s.err != nil {
		return 0, s.err
	}
	s.totals[consumer] += n
	return s.totals[consumer], nil
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }
func payload(n int) []byte               { return bytes.Repeat([]byte{'v'}, n) }
func digest(b []byte) string             { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }
func obj(state string, data []byte) Object {
	return Object{video, objectKey, int64(len(data)), digest(data), state}
}

type rig struct {
	h     *Handler
	appr  *fakeApprover
	store *fakeStorage
	clk   *clock
}

func newRig(t *testing.T, state string, data []byte, ttl time.Duration, lim fixedLimits) *rig {
	t.Helper()
	o := obj(state, data)
	r := &rig{
		appr:  &fakeApprover{rows: map[string]Object{oid: o}},
		store: &fakeStorage{objects: map[string][]byte{objectKey: data}},
		clk:   &clock{t: time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)},
	}
	r.h = New(r.appr, r.store, lim, Options{CacheTTL: ttl, Now: r.clk.now})
	return r
}

func (r *rig) do(t *testing.T, method, target string, ranges ...string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "/", nil)
	req.RequestURI = target // the raw request-target, as the server delivers it
	for _, v := range ranges {
		req.Header.Add("Range", v)
	}
	w := httptest.NewRecorder()
	r.h.ServeHTTP(w, req)
	assertNoLeak(t, w)
	return w
}

// Every response: no caching, no redirect, and no header that carries the
// object key or any part of it.
func assertNoLeak(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	if got := w.Header().Get("Cache-Control"); got != "private, no-store" {
		t.Errorf("Cache-Control = %q", got)
	}
	if w.Code >= 300 && w.Code < 400 || w.Header().Get("Location") != "" {
		t.Errorf("redirect: %d %q", w.Code, w.Header().Get("Location"))
	}
	for name, vals := range w.Header() {
		for _, v := range vals {
			if strings.Contains(v, "secret-bucket-prefix") || strings.Contains(v, "streaming-playlists") {
				t.Errorf("header %s leaks the object key: %q", name, v)
			}
		}
	}
	if w.Code >= 400 && w.Body.Len() != 0 {
		t.Errorf("refusal %d carries a body of %d bytes", w.Code, w.Body.Len())
	}
}

func TestServesAnApprovedObject(t *testing.T) {
	data := payload(100)
	r := newRig(t, StatePinned, data, 0, fixedLimits{})
	w := r.do(t, http.MethodGet, route)
	if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), data) {
		t.Fatalf("GET = %d, %d bytes", w.Code, w.Body.Len())
	}
	if w.Header().Get("Content-Type") != "application/octet-stream" || w.Header().Get("Content-Length") != "100" {
		t.Fatalf("headers = %v", w.Header())
	}
}

func TestRefusesWhatIsNotApproved(t *testing.T) {
	data := payload(10)
	cases := map[string]*Object{
		"unknown oid":    nil,
		"other video":    {otherVid, objectKey, 10, digest(data), StatePinned},
		"withdrawing":    {video, objectKey, 10, digest(data), "withdrawing"},
		"withdrawn":      {video, objectKey, 10, digest(data), "withdrawn"},
		"failed":         {video, objectKey, 10, digest(data), "failed"},
		"empty state":    {video, objectKey, 10, digest(data), ""},
		"upper video id": {strings.ToUpper(video), objectKey, 10, digest(data), StatePinned},
	}
	for name, o := range cases {
		r := newRig(t, StatePinned, data, 10*time.Second, fixedLimits{})
		r.appr.set(oid, o)
		if w := r.do(t, http.MethodGet, route); w.Code != http.StatusNotFound {
			t.Errorf("%s: GET = %d, want 404", name, w.Code)
		}
		if r.store.reads != 0 {
			t.Errorf("%s: storage was read %d times", name, r.store.reads)
		}
		// A refusal is never cached: the next request asks again.
		r.do(t, http.MethodGet, route)
		if r.appr.count() != 2 {
			t.Errorf("%s: approver asked %d times over two requests, want 2", name, r.appr.count())
		}
	}
}

func TestRefusesMalformedTargetsAndOtherMethods(t *testing.T) {
	r := newRig(t, StatePinned, payload(10), 0, fixedLimits{})
	for _, target := range []string{
		"/", route + "/", route + "/extra", route + "?x=1", "/" + route,
		"/v1/references/" + strings.ToUpper(video) + "/" + oid,
		"/v1/references/" + video + "/" + oid[:63],
		"/v1/references/" + video + "/../" + oid,
		"/v1/references/" + video + "/" + oid[:62] + "%41",
		"http://ipfs-reference-origin:8785" + route,
	} {
		if w := r.do(t, http.MethodGet, target); w.Code != http.StatusNotFound {
			t.Errorf("GET %q = %d, want 404", target, w.Code)
		}
	}
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch, http.MethodOptions, "PROPFIND"} {
		if w := r.do(t, m, route); w.Code != http.StatusNotFound {
			t.Errorf("%s = %d, want 404", m, w.Code)
		}
	}
	if r.appr.count() != 0 {
		t.Fatalf("approver asked %d times for requests outside the route", r.appr.count())
	}
}

func TestRangeHandling(t *testing.T) {
	big := payload(3 * block)
	cases := []struct {
		name   string
		data   []byte
		ranges []string
		status int
		body   string // expected Content-Range on 206/416
	}{
		{"small object, no range", payload(10), nil, 200, ""},
		{"large object, no range", big, nil, 416, "bytes */3145728"},
		{"one block", big, []string{"bytes=0-1048575"}, 206, "bytes 0-1048575/3145728"},
		{"block plus one", big, []string{"bytes=0-1048576"}, 416, "bytes */3145728"},
		{"open-ended tail", big, []string{"bytes=2097152-"}, 206, "bytes 2097152-3145727/3145728"},
		{"open-ended too long", big, []string{"bytes=0-"}, 416, "bytes */3145728"},
		{"end clamped to size", payload(10), []string{"bytes=4-99"}, 206, "bytes 4-9/10"},
		{"start past end", payload(10), []string{"bytes=10-11"}, 416, "bytes */10"},
		{"inverted", payload(10), []string{"bytes=5-4"}, 416, "bytes */10"},
		{"suffix", payload(10), []string{"bytes=-5"}, 416, "bytes */10"},
		{"multi-range", payload(10), []string{"bytes=0-1,4-5"}, 416, "bytes */10"},
		{"two headers", payload(10), []string{"bytes=0-1", "bytes=4-5"}, 416, "bytes */10"},
		{"other unit", payload(10), []string{"items=0-1"}, 416, "bytes */10"},
		{"spaces", payload(10), []string{"bytes= 0-1"}, 416, "bytes */10"},
		{"empty object, range", nil, []string{"bytes=0-0"}, 416, "bytes */0"},
	}
	for _, c := range cases {
		r := newRig(t, StatePinned, c.data, 0, fixedLimits{})
		w := r.do(t, http.MethodGet, route, c.ranges...)
		if w.Code != c.status {
			t.Errorf("%s: status %d, want %d", c.name, w.Code, c.status)
			continue
		}
		if got := w.Header().Get("Content-Range"); got != c.body {
			t.Errorf("%s: Content-Range %q, want %q", c.name, got, c.body)
		}
		if c.status == 206 {
			first, _ := strconv.Atoi(strings.Fields(strings.NewReplacer("-", " ", "/", " ").Replace(c.body))[1])
			if !bytes.Equal(w.Body.Bytes(), c.data[first:first+w.Body.Len()]) || w.Header().Get("Content-Length") != strconv.Itoa(w.Body.Len()) {
				t.Errorf("%s: body/length mismatch", c.name)
			}
		}
		if c.status == 416 && r.store.reads != 0 {
			t.Errorf("%s: storage read before refusing the range", c.name)
		}
	}
}

func TestHeadReturnsNoBodyAndReadsNoStorage(t *testing.T) {
	r := newRig(t, StatePinned, payload(3*block), 0, fixedLimits{})
	w := r.do(t, http.MethodHead, route)
	if w.Code != 200 || w.Body.Len() != 0 || w.Header().Get("Content-Length") != strconv.Itoa(3*block) {
		t.Fatalf("HEAD = %d, body %d, length %q", w.Code, w.Body.Len(), w.Header().Get("Content-Length"))
	}
	w = r.do(t, http.MethodHead, route, "bytes=0-9")
	if w.Code != 206 || w.Body.Len() != 0 || w.Header().Get("Content-Length") != "10" {
		t.Fatalf("ranged HEAD = %d, body %d, length %q", w.Code, w.Body.Len(), w.Header().Get("Content-Length"))
	}
	if r.store.reads != 0 {
		t.Fatalf("HEAD read storage %d times", r.store.reads)
	}
}

// A positive answer is reused for at most the TTL, and the constructor clamps
// any TTL to 10 s: a withdrawn approval stops reads within that bound.
func TestApprovalCacheRevokesWithinTenSeconds(t *testing.T) {
	r := newRig(t, StatePinned, payload(10), time.Hour, fixedLimits{})
	r.do(t, http.MethodGet, route)
	r.appr.set(oid, nil) // withdrawn
	r.clk.advance(10*time.Second - time.Nanosecond)
	if w := r.do(t, http.MethodGet, route); w.Code != 200 {
		t.Fatalf("within the TTL: %d, want the cached 200", w.Code)
	}
	r.clk.advance(time.Nanosecond)
	if w := r.do(t, http.MethodGet, route); w.Code != 404 {
		t.Fatalf("at 10 s: %d, want 404", w.Code)
	}
	// A clock that steps backwards must not extend an entry either.
	r2 := newRig(t, StatePinned, payload(10), 5*time.Second, fixedLimits{})
	r2.do(t, http.MethodGet, route)
	r2.appr.set(oid, nil)
	r2.clk.advance(-time.Hour)
	if w := r2.do(t, http.MethodGet, route); w.Code != 404 {
		t.Fatalf("after a backwards clock step: %d, want 404", w.Code)
	}
}

func TestApproverErrorIsUnavailableAndNotCached(t *testing.T) {
	r := newRig(t, StatePinned, payload(10), 10*time.Second, fixedLimits{})
	r.appr.err = errors.New("db down")
	if w := r.do(t, http.MethodGet, route); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET = %d, want 503", w.Code)
	}
	r.appr.err = nil
	r.appr.set(oid, nil)
	if w := r.do(t, http.MethodGet, route); w.Code != 404 {
		t.Fatalf("GET after error = %d, want 404", w.Code)
	}
}

// There is no second approval check after the storage read: within the TTL it
// would only re-read the cache. Withdrawal is honoured when the cached entry
// expires, and not later (spec §0.3: at most 10 s).
func TestWithdrawalLandsWhenTheEntryExpires(t *testing.T) {
	r := newRig(t, StatePinned, payload(10), 3*time.Second, fixedLimits{})
	r.do(t, http.MethodGet, route)
	r.store.during = func(context.Context) error { r.appr.set(oid, nil); return nil } // withdrawn mid-read
	if w := r.do(t, http.MethodGet, route); w.Code != 200 {
		t.Fatalf("read inside the TTL: %d, want 200 from the cached approval", w.Code)
	}
	r.store.during = nil
	r.clk.advance(3*time.Second - time.Nanosecond)
	if w := r.do(t, http.MethodGet, route); w.Code != 200 {
		t.Fatalf("just inside the TTL: %d, want 200", w.Code)
	}
	r.clk.advance(time.Nanosecond)
	if w := r.do(t, http.MethodGet, route); w.Code != 404 {
		t.Fatalf("at the TTL: %d, want 404", w.Code)
	}
}

// A slow bucket must not stack 1 MiB buffers: requests over the in-flight
// limit get an empty 503, and a storage read that outlives ReadTimeout is a 502.
func TestInFlightLimitAndReadTimeout(t *testing.T) {
	r := newRig(t, StatePinned, payload(10), 0, fixedLimits{})
	r.h = New(r.appr, r.store, fixedLimits{}, Options{Now: r.clk.now, MaxInFlight: 1, ReadTimeout: time.Hour})
	entered, release := make(chan struct{}), make(chan struct{})
	r.store.during = func(context.Context) error { close(entered); <-release; return nil }
	done := make(chan int)
	go func() {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RequestURI = route
		r.h.ServeHTTP(w, req)
		done <- w.Code
	}()
	<-entered
	if w := r.do(t, http.MethodGet, route); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("over the in-flight limit: %d, want 503", w.Code)
	}
	close(release)
	if code := <-done; code != 200 {
		t.Fatalf("the in-flight read: %d, want 200", code)
	}
	r.store.during = nil
	if w := r.do(t, http.MethodGet, route); w.Code != 200 {
		t.Fatalf("after the slot freed: %d, want 200", w.Code)
	}

	r.h = New(r.appr, r.store, fixedLimits{}, Options{Now: r.clk.now, ReadTimeout: 20 * time.Millisecond})
	r.store.during = func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
	if w := r.do(t, http.MethodGet, route); w.Code != http.StatusBadGateway {
		t.Fatalf("read past the timeout: %d, want 502", w.Code)
	}
	if d := New(r.appr, r.store, fixedLimits{}, Options{}); cap(d.slots) != DefaultMaxInFlight || d.readTimeout != DefaultReadTimeout {
		t.Fatalf("defaults: %d slots, %v timeout", cap(d.slots), d.readTimeout)
	}
}

// A key overwritten in the bucket is caught on a ranged read too: the bucket's
// total size must equal the ledger's.
func TestBucketSizeMustMatchTheLedger(t *testing.T) {
	r := newRig(t, StatePinned, payload(3*block), 0, fixedLimits{})
	r.store.size = 3*block + 1
	if w := r.do(t, http.MethodGet, route, "bytes=0-9"); w.Code != http.StatusBadGateway {
		t.Fatalf("size drift on a ranged read: %d, want 502", w.Code)
	}
}

// Storage trouble is a 502 with no body: never a redirect, never a partial or
// mismatched object.
func TestStorageFailuresAreBadGatewayNeverRedirects(t *testing.T) {
	data := payload(10)
	r := newRig(t, StatePinned, data, 0, fixedLimits{})
	r.store.err = errors.New("302 Found: https://bucket.example.com/" + objectKey)
	if w := r.do(t, http.MethodGet, route); w.Code != http.StatusBadGateway {
		t.Fatalf("storage error: %d, want 502", w.Code)
	}
	r.store.err, r.store.short = nil, true
	if w := r.do(t, http.MethodGet, route); w.Code != http.StatusBadGateway {
		t.Fatalf("short read: %d, want 502", w.Code)
	}
	r.store.short = false
	r.store.objects[objectKey] = payload(10)[:9]
	r.store.objects[objectKey] = append(r.store.objects[objectKey], 'x') // same size, different bytes
	if w := r.do(t, http.MethodGet, route); w.Code != http.StatusBadGateway {
		t.Fatalf("hash mismatch on a full read: %d, want 502", w.Code)
	}
}

// A ledger row without a recorded hash (HLS objects have none; migration 0202)
// is served on the size check alone: whole-object reads skip the hash
// comparison, and a size drift is still a 502. The node's own block hash is
// what refuses changed bytes. A row that does carry a hash keeps the check
// (TestStorageFailuresAreBadGatewayNeverRedirects).
func TestObjectWithoutARecordedHashIsCheckedBySizeOnly(t *testing.T) {
	data := payload(10)
	r := newRig(t, StatePinned, data, 0, fixedLimits{})
	o := obj(StatePinned, data)
	o.SHA256 = ""
	r.appr.set(oid, &o)
	r.store.objects[objectKey] = append(payload(10)[:9], 'x') // same size, different bytes
	if w := r.do(t, http.MethodGet, route); w.Code != http.StatusOK || w.Body.String() != string(r.store.objects[objectKey]) {
		t.Fatalf("hashless full read: %d %q, want 200 with the stored bytes", w.Code, w.Body.String())
	}
	r.store.size = 11
	if w := r.do(t, http.MethodGet, route); w.Code != http.StatusBadGateway {
		t.Fatalf("hashless size drift: %d, want 502", w.Code)
	}
}

// Rulings 4 and 6: the daily budget caps enrolment reads; exhausting it leaves
// viewer (pinned) reads working.
func TestDailyBudgetStopsEnrolmentReadsOnly(t *testing.T) {
	data := payload(block)
	const daily = 1 << 30
	r := newRig(t, StateEnrolling, data, 0, fixedLimits{daily: daily})
	sink := &fakeSink{totals: map[string]int64{ConsumerEnrolment: daily - block}}
	if err := r.h.Flush(context.Background(), sink); err != nil {
		t.Fatal(err)
	}
	if w := r.do(t, http.MethodGet, route); w.Code != 200 {
		t.Fatalf("last block under the cap: %d, want 200", w.Code)
	}
	w := r.do(t, http.MethodGet, route)
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != strconv.Itoa(12*3600) {
		t.Fatalf("over the cap: %d Retry-After %q, want 429 until UTC midnight", w.Code, w.Header().Get("Retry-After"))
	}
	// The same object once pinned is a viewer read: no daily cap.
	r.appr.set(oid, &Object{video, objectKey, block, digest(data), StatePinned})
	if w := r.do(t, http.MethodGet, route); w.Code != 200 {
		t.Fatalf("pinned read with the budget spent: %d, want 200", w.Code)
	}
	if err := r.h.Flush(context.Background(), sink); err != nil {
		t.Fatal(err)
	}
	if sink.totals[ConsumerEnrolment] != daily || sink.totals[ConsumerGateway] != block {
		t.Fatalf("counted %v", sink.totals)
	}
}

func TestFlushKeepsBytesWhenTheSinkFails(t *testing.T) {
	r := newRig(t, StatePinned, payload(10), 0, fixedLimits{})
	r.do(t, http.MethodGet, route)
	sink := &fakeSink{totals: map[string]int64{}, err: errors.New("db down")}
	if err := r.h.Flush(context.Background(), sink); err == nil {
		t.Fatal("Flush hid the sink error")
	}
	sink.err = nil
	if err := r.h.Flush(context.Background(), sink); err != nil || sink.totals[ConsumerGateway] != 10 {
		t.Fatalf("after retry: %v %v", err, sink.totals)
	}
}

// 0 or negative settings mean the ruled defaults, never "unlimited".
func TestNonPositiveLimitsMeanTheDefaults(t *testing.T) {
	if DefaultDailyBudgetBytes != instancesettings.DefaultIPFSReferenceDailyBudgetBytes ||
		DefaultGatewayBytesPerSecond != instancesettings.DefaultIPFSReferenceGatewayBytesPerSecond {
		t.Fatal("origin defaults drifted from the instance-settings defaults")
	}
	r := newRig(t, StateEnrolling, payload(block), 0, fixedLimits{daily: -1, rate: 0})
	sink := &fakeSink{totals: map[string]int64{ConsumerEnrolment: DefaultDailyBudgetBytes}}
	_ = r.h.Flush(context.Background(), sink)
	if w := r.do(t, http.MethodGet, route); w.Code != http.StatusTooManyRequests {
		t.Fatalf("daily 0 read as unlimited: %d", w.Code)
	}
	r2 := newRig(t, StatePinned, payload(block), 0, fixedLimits{rate: -5})
	served := 0
	for range 20 {
		if r2.do(t, http.MethodGet, route).Code == 200 {
			served++
		}
	}
	if want := int(DefaultGatewayBytesPerSecond / block); served != want {
		t.Fatalf("served %d blocks in one instant, want %d (one second at the default ceiling)", served, want)
	}
}

// Ruling 12: the viewer ceiling is a throughput limit with a 429 and a
// Retry-After, refilling over time.
func TestGatewayThroughputCeiling(t *testing.T) {
	r := newRig(t, StatePinned, payload(block), 0, fixedLimits{rate: block / 4})
	if w := r.do(t, http.MethodGet, route); w.Code != 200 {
		t.Fatalf("first block: %d", w.Code)
	}
	w := r.do(t, http.MethodGet, route)
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "4" {
		t.Fatalf("second block: %d Retry-After %q, want 429 / 4", w.Code, w.Header().Get("Retry-After"))
	}
	r.clk.advance(4 * time.Second)
	if w := r.do(t, http.MethodGet, route); w.Code != 200 {
		t.Fatalf("after refill: %d", w.Code)
	}
}

func TestNewClampsTheCacheTTL(t *testing.T) {
	for in, want := range map[time.Duration]time.Duration{-time.Second: 0, 0: 0, 3 * time.Second: 3 * time.Second, time.Minute: MaxApprovalTTL} {
		if got := New(&fakeApprover{}, &fakeStorage{}, fixedLimits{}, Options{CacheTTL: in}).ttl; got != want {
			t.Errorf("TTL %v -> %v, want %v", in, got, want)
		}
	}
	if MaxApprovalTTL != 10*time.Second {
		t.Fatalf("MaxApprovalTTL = %v", MaxApprovalTTL)
	}
}
