// Package origin is the reference node's only way to the bucket (spec §0.3).
// The node keeps a URL per block, not the bytes, and reads every block back
// through this handler, which serves an object only while the ledger approves
// it. It holds no byte cache, and caches a positive approval for at most
// MaxApprovalTTL, so a withdrawal is honoured within that bound (and not
// sooner: a read that starts on a cached approval completes).
//
// The handler is pure: the ledger, the bucket and the settings come in through
// the interfaces below, satisfied by the ipfs-reference-origin subcommand.
package origin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vidra/vidra-core/internal/ipfsreference"
)

const (
	// The ledger states the origin serves, and the budget consumers it counts
	// against (ipfs_reference_budget_days.consumer).
	StateEnrolling, StatePinned        = "enrolling", "pinned"
	ConsumerEnrolment, ConsumerGateway = "enrolment", "gateway"

	// MaxApprovalTTL bounds the positive approval cache (spec §0.3); New
	// clamps any longer TTL to it.
	MaxApprovalTTL = 10 * time.Second

	// Each read buffers up to one block, and anonymous gateway traffic
	// reaches the origin through the node, so concurrency and storage time
	// are bounded: a slow bucket must not stack buffers.
	DefaultMaxInFlight = 48
	DefaultReadTimeout = 15 * time.Second

	// The ruled defaults (rulings 4 and 12), used whenever a setting reads 0
	// or negative, so a bad value never means "unlimited". A test pins them to
	// the instance-settings defaults; they are copied because that package
	// depends on the store.
	DefaultDailyBudgetBytes      int64 = 25 << 30
	DefaultGatewayBytesPerSecond int64 = 100_000_000 / 8
)

// Object is one approved ledger row (ReferenceObjectApproval). VideoID is the
// lower-case canonical UUID. SHA256 is "" when the ledger records no hash.
type Object struct {
	VideoID, ObjectKey string
	Size               int64
	SHA256, State      string
}

// Approver answers whether oid may be served now. ok is false for an unknown
// or unapprovable oid; err is for a failed lookup.
type Approver interface {
	Approve(ctx context.Context, oid string) (o Object, ok bool, err error)
}

// Storage reads exactly length bytes of key starting at start, and reports the
// object's total size in the bucket. It must not follow redirects or hand back
// anything but the object's own bytes.
type Storage interface {
	ReadRange(ctx context.Context, key string, start, length int64) (body io.ReadCloser, total int64, err error)
}

// Limits returns the current admin settings: the daily budget for enrolment
// and swarm reads, and the viewer gateway throughput ceiling.
type Limits interface {
	ReferenceLimits() (dailyBudgetBytes, gatewayBytesPerSecond int64)
}

// BudgetSink adds n bytes to today's (UTC) counter for consumer and returns
// the new day total (AddReferenceBudgetBytes).
type BudgetSink interface {
	AddBudgetBytes(ctx context.Context, consumer string, n int64) (int64, error)
}

// Options tunes a Handler. A CacheTTL of 0 or less disables the cache;
// MaxInFlight and ReadTimeout of 0 or less mean the defaults.
type Options struct {
	CacheTTL    time.Duration
	Now         func() time.Time
	MaxInFlight int
	ReadTimeout time.Duration
}

// Handler serves GET and HEAD /v1/references/<video>/<oid>.
type Handler struct {
	approver Approver
	storage  Storage
	limits   Limits
	now      func() time.Time
	ttl      time.Duration

	slots       chan struct{}
	readTimeout time.Duration

	mu    sync.Mutex
	cache map[string]cached

	viewers bucket
	// pending counts bytes served since the last Flush; enrolledToday is
	// the enrolment day total the last Flush learned.
	pendingEnrolment, pendingGateway, enrolledToday atomic.Int64
}

type cached struct {
	obj     Object
	at, exp time.Time
}

// New builds a Handler. The cache TTL is clamped to MaxApprovalTTL. Call
// Flush once before serving so the daily budget starts from today's total.
func New(a Approver, s Storage, l Limits, o Options) *Handler {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.MaxInFlight <= 0 {
		o.MaxInFlight = DefaultMaxInFlight
	}
	if o.ReadTimeout <= 0 {
		o.ReadTimeout = DefaultReadTimeout
	}
	return &Handler{approver: a, storage: s, limits: l, now: o.Now,
		ttl: min(max(o.CacheTTL, 0), MaxApprovalTTL), cache: map[string]cached{},
		slots: make(chan struct{}, o.MaxInFlight), readTimeout: o.ReadTimeout}
}

// Flush moves the pending byte counts to sink and refreshes today's enrolment
// total. Bytes the sink refuses stay pending for the next Flush.
func (h *Handler) Flush(ctx context.Context, sink BudgetSink) error {
	n := h.pendingEnrolment.Swap(0)
	total, err := sink.AddBudgetBytes(ctx, ConsumerEnrolment, n) // also when 0: learns the day's total
	if err != nil {
		h.pendingEnrolment.Add(n)
		return err
	}
	h.enrolledToday.Store(total)
	if n = h.pendingGateway.Swap(0); n > 0 {
		if _, err = sink.AddBudgetBytes(ctx, ConsumerGateway, n); err != nil {
			h.pendingGateway.Add(n)
		}
	}
	return err
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	head := r.Method == http.MethodHead
	// The raw request-target, not r.URL: the route must be matched exactly as
	// the node sent it, before any path cleaning.
	video, oid, err := ipfsreference.ParseOriginPath(r.RequestURI)
	if err != nil || (r.Method != http.MethodGet && !head) {
		refuse(w, http.StatusNotFound)
		return
	}
	select {
	case h.slots <- struct{}{}:
		defer func() { <-h.slots }()
	default:
		refuse(w, http.StatusServiceUnavailable)
		return
	}
	obj, status := h.approve(r.Context(), video, oid)
	if status != 0 {
		refuse(w, status)
		return
	}
	code, start, length := bounds(r.Header.Values("Range"), obj.Size, head)
	if code == http.StatusRequestedRangeNotSatisfiable {
		w.Header().Set("Content-Range", "bytes */"+strconv.FormatInt(obj.Size, 10))
		refuse(w, code)
		return
	}
	var body []byte
	if !head {
		if wait := h.charge(obj.State, length); wait > 0 {
			w.Header().Set("Retry-After", strconv.FormatInt(int64(math.Ceil(wait.Seconds())), 10))
			refuse(w, http.StatusTooManyRequests)
			return
		}
		if body, status = h.read(r.Context(), obj, start, length); status != 0 {
			refuse(w, status)
			return
		}
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	if code == http.StatusPartialContent {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, start+length-1, obj.Size))
	}
	w.WriteHeader(code)
	_, _ = w.Write(body)
}

func refuse(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(status)
}

// approve returns the object, or a refusal status. Only a full approval for
// this video is cached; a refusal or an error never is.
func (h *Handler) approve(ctx context.Context, video, oid string) (Object, int) {
	now := h.now()
	h.mu.Lock()
	c, hit := h.cache[oid]
	h.mu.Unlock()
	// A clock stepping backwards ends an entry too, so no step extends one.
	if hit && now.Before(c.exp) && !now.Before(c.at) {
		if c.obj.VideoID != video {
			return Object{}, http.StatusNotFound
		}
		return c.obj, 0
	}
	obj, ok, err := h.approver.Approve(ctx, oid)
	if err != nil {
		return Object{}, http.StatusServiceUnavailable
	}
	if !ok || obj.VideoID != video || (obj.State != StateEnrolling && obj.State != StatePinned) || obj.Size < 0 {
		h.mu.Lock()
		delete(h.cache, oid)
		h.mu.Unlock()
		return Object{}, http.StatusNotFound
	}
	if h.ttl > 0 {
		h.mu.Lock()
		if len(h.cache) >= 4096 {
			clear(h.cache) // bounded memory; entries are cheap to refetch
		}
		h.cache[oid] = cached{obj: obj, at: now, exp: now.Add(h.ttl)}
		h.mu.Unlock()
	}
	return obj, 0
}

var singleRange = regexp.MustCompile(`^bytes=([0-9]{1,15})-([0-9]{0,15})$`)

// bounds mirrors the per-video origin: no Range serves a whole object of at
// most one block (or any HEAD); otherwise exactly one bytes=start-[end] range
// of at most one block. Everything else, multi-range and suffix ranges
// included, is 416.
func bounds(ranges []string, size int64, head bool) (code int, start, length int64) {
	if len(ranges) == 0 && (head || size <= ipfsreference.ChunkSize) {
		return http.StatusOK, 0, size
	}
	if len(ranges) == 1 {
		if m := singleRange.FindStringSubmatch(ranges[0]); m != nil {
			start, _ = strconv.ParseInt(m[1], 10, 64)
			end := size - 1
			if m[2] != "" {
				e, _ := strconv.ParseInt(m[2], 10, 64)
				end = min(e, end)
			}
			if start <= end && end-start+1 <= ipfsreference.ChunkSize {
				return http.StatusPartialContent, start, end - start + 1
			}
		}
	}
	return http.StatusRequestedRangeNotSatisfiable, 0, 0
}

// charge counts a read against its consumer and returns how long to wait if it
// must be refused. Pinned rows are viewer (gateway) reads: throughput-limited,
// never capped daily. Enrolling rows are enrolment reads: capped daily, so
// exhausting that cap never stops a pinned read.
func (h *Handler) charge(state string, n int64) time.Duration {
	daily, rate := h.limits.ReferenceLimits()
	if daily <= 0 {
		daily = DefaultDailyBudgetBytes
	}
	if rate <= 0 {
		rate = DefaultGatewayBytesPerSecond
	}
	now := h.now()
	if state == StatePinned {
		if wait := h.viewers.take(now, rate, n); wait > 0 {
			return wait
		}
		h.pendingGateway.Add(n)
		return 0
	}
	if h.enrolledToday.Load()+h.pendingEnrolment.Add(n) > daily {
		h.pendingEnrolment.Add(-n)
		utc := now.UTC()
		return time.Date(utc.Year(), utc.Month(), utc.Day()+1, 0, 0, 0, 0, time.UTC).Sub(utc)
	}
	return 0
}

// read fetches the range within ReadTimeout and checks it: the bucket's total
// size equals the ledger's (so an overwritten key is caught on a ranged read,
// not only by the node's block hash), exactly length bytes, and the recorded
// sha256 when the range is the whole object and the ledger has one. HLS
// objects carry none (core records no hash for them; migration 0202), so for
// them the size check and the node's per-block hash are the integrity checks. Any fault is a 502: the object is
// still approved, so this is a storage failure, not a refusal.
func (h *Handler) read(ctx context.Context, obj Object, start, length int64) ([]byte, int) {
	ctx, cancel := context.WithTimeout(ctx, h.readTimeout)
	defer cancel()
	rc, total, err := h.storage.ReadRange(ctx, obj.ObjectKey, start, length)
	if err != nil {
		return nil, http.StatusBadGateway
	}
	if total != obj.Size {
		_ = rc.Close()
		return nil, http.StatusBadGateway
	}
	defer func() { _ = rc.Close() }()
	var buf bytes.Buffer
	if n, err := io.Copy(&buf, io.LimitReader(rc, length+1)); err != nil || n != length {
		return nil, http.StatusBadGateway
	}
	if length == obj.Size && obj.SHA256 != "" {
		if sum := sha256.Sum256(buf.Bytes()); hex.EncodeToString(sum[:]) != obj.SHA256 {
			return nil, http.StatusBadGateway
		}
	}
	return buf.Bytes(), 0
}

// bucket is a token bucket over all viewer reads, holding at most one second
// of the ceiling (and never less than one block, so a block is always
// servable).
type bucket struct {
	mu     sync.Mutex
	tokens float64
	at     time.Time
}

func (b *bucket) take(now time.Time, rate, n int64) time.Duration {
	burst := float64(max(rate, ipfsreference.ChunkSize))
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.at.IsZero() {
		b.tokens, b.at = burst, now
	} else if d := now.Sub(b.at); d > 0 { // a backwards clock step refills nothing
		b.tokens, b.at = min(burst, b.tokens+d.Seconds()*float64(rate)), now
	}
	if b.tokens < float64(n) {
		return time.Duration((float64(n) - b.tokens) / float64(rate) * float64(time.Second))
	}
	b.tokens -= float64(n)
	return 0
}
