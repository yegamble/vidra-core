package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vidra/vidra-core/internal/imagenorm"
	"github.com/vidra/vidra-core/internal/profileimage"
	"github.com/vidra/vidra-core/internal/storage"
)

// blockingPutBackend parks the first Put until released: an upload that has
// finished decoding but not finished storing.
type blockingPutBackend struct {
	storage.Backend
	first            atomic.Bool
	entered, release chan struct{}
}

func (b *blockingPutBackend) Put(ctx context.Context, key string, r io.Reader) (int64, error) {
	if b.first.CompareAndSwap(false, true) {
		close(b.entered)
		<-b.release
	}
	return b.Backend.Put(ctx, key, r)
}

// TestIdentityImageSlotHeldUntilStored: the account's slot covers the whole
// replace (delete old, put new, record), not just the decode. Two overlapping
// replaces would each work from the same old key and leave an object nothing
// references.
func TestIdentityImageSlotHeldUntilStored(t *testing.T) {
	local, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	blobs := &blockingPutBackend{Backend: local, entered: make(chan struct{}), release: make(chan struct{})}
	srv := profileImageServerWith(t, testConfig(),
		WithProfileImageService(profileimage.NewService(newImageFakeRepo(), blobs)), WithMediaStorage(blobs))
	tok, _ := registerUser(t, srv, `{"username":"ada","email":"ada@example.test","password":"supersecret"}`)

	done := make(chan int, 1)
	go func() { done <- uploadImageBytes(srv, "/api/v1/me/avatar", "me.jpg", testJPEG(8, 8, "1"), tok).Code }()
	select {
	case <-blobs.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the upload never reached storage")
	}
	rec := uploadImageBytes(srv, "/api/v1/me/avatar", "me.png", testPNG(8, 8, "2"), tok)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Errorf("upload while the first is still storing = %d Retry-After=%q, want 429 with Retry-After", rec.Code, rec.Header().Get("Retry-After"))
	}
	close(blobs.release)
	if code := <-done; code != http.StatusCreated {
		t.Errorf("first upload = %d, want 201", code)
	}
	if rec := uploadImageBytes(srv, "/api/v1/me/avatar", "me.png", testPNG(8, 8, "3"), tok); rec.Code != http.StatusCreated {
		t.Errorf("after the first finished = %d, want 201 (slot not released)", rec.Code)
	}
}

// TestIdentityImageSlotReleasedOnEveryRefusal: a refused upload must not leave
// the account locked out.
func TestIdentityImageSlotReleasedOnEveryRefusal(t *testing.T) {
	srv := profileImageServer(t)
	srv.identityImageLimit = nil // a dozen uploads; the per-user budget is not under test here
	tok, _ := registerUser(t, srv, `{"username":"ada","email":"ada@example.test","password":"supersecret"}`)
	for _, e := range []error{imagenorm.ErrBusy, imagenorm.ErrTooLarge, imagenorm.ErrUnsupported, io.ErrUnexpectedEOF} {
		srv.imageNorm.normalize = func(context.Context, imagenorm.Class, []byte) (imagenorm.Result, error) {
			return imagenorm.Result{}, e
		}
		if rec := uploadImageBytes(srv, "/api/v1/me/avatar", "me.jpg", testJPEG(8, 8, "x"), tok); rec.Code == http.StatusCreated {
			t.Fatalf("%v: stub not refused", e)
		}
		// A result whose extension and content type disagree is refused too.
		srv.imageNorm.normalize = func(context.Context, imagenorm.Class, []byte) (imagenorm.Result, error) {
			return imagenorm.Result{Data: []byte("x"), Ext: ".png", ContentType: "image/jpeg"}, nil
		}
		if rec := uploadImageBytes(srv, "/api/v1/me/avatar", "me.jpg", testJPEG(8, 8, "x"), tok); rec.Code != http.StatusInternalServerError {
			t.Fatalf("mismatched result = %d, want 500", rec.Code)
		}
		srv.imageNorm.normalize = imagenorm.Normalize
		if rec := uploadImageBytes(srv, "/api/v1/me/avatar", "me.jpg", testJPEG(8, 8, "y"), tok); rec.Code != http.StatusCreated {
			t.Fatalf("after %v: upload = %d, want 201 (slot leaked)", e, rec.Code)
		}
	}
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }
func (s *syncBuf) Reset()                      { s.mu.Lock(); defer s.mu.Unlock(); s.b.Reset() }

// TestIdentityImageBackpressureEnvelope: the two "come back later" answers carry
// their own stable code and a message that says what to do, and — being
// expected conditions — are not logged as errors.
func TestIdentityImageBackpressureEnvelope(t *testing.T) {
	logs := &syncBuf{}
	srv := profileImageServerWith(t, testConfig(), WithLogger(slog.New(slog.NewTextHandler(logs, nil))))
	tok, _ := registerUser(t, srv, `{"username":"ada","email":"ada@example.test","password":"supersecret"}`)
	check := func(rec interface {
		Result() *http.Response
	}, body []byte, status int, code, msgPart string) {
		t.Helper()
		var er ErrorResponse
		_ = json.Unmarshal(body, &er)
		if got := rec.Result().StatusCode; got != status || er.Error.Code != code || !strings.Contains(er.Error.Message, msgPart) {
			t.Errorf("status=%d code=%q message=%q, want %d %q with a message containing %q", got, er.Error.Code, er.Error.Message, status, code, msgPart)
		}
		if rec.Result().Header.Get("Retry-After") == "" {
			t.Errorf("%s: no Retry-After", code)
		}
		if strings.Contains(string(body), "imagenorm") {
			t.Errorf("%s: body leaks the internal error: %s", code, body)
		}
	}

	// 503: the decode budget is full.
	srv.imageNorm.normalize = func(context.Context, imagenorm.Class, []byte) (imagenorm.Result, error) {
		return imagenorm.Result{}, imagenorm.ErrBusy
	}
	logs.Reset()
	rec := uploadImageBytes(srv, "/api/v1/me/avatar", "me.jpg", testJPEG(8, 8, "x"), tok)
	check(rec, rec.Body.Bytes(), http.StatusServiceUnavailable, "image_busy", "try again")
	if out := logs.String(); strings.Contains(out, "level=ERROR") {
		t.Errorf("a busy refusal was logged at ERROR:\n%s", out)
	}

	// 429: this account already has one in flight.
	entered, release := make(chan struct{}), make(chan struct{})
	srv.imageNorm.normalize = func(ctx context.Context, c imagenorm.Class, src []byte) (imagenorm.Result, error) {
		close(entered)
		<-release
		return imagenorm.Normalize(ctx, c, src)
	}
	done := make(chan int, 1)
	go func() { done <- uploadImageBytes(srv, "/api/v1/me/avatar", "me.jpg", testJPEG(8, 8, "1"), tok).Code }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the upload never reached the decoder")
	}
	rec = uploadImageBytes(srv, "/api/v1/me/banner", "me.jpg", testJPEG(8, 8, "2"), tok)
	check(rec, rec.Body.Bytes(), http.StatusTooManyRequests, "image_upload_in_flight", "already being processed")
	close(release)
	<-done
	if out := logs.String(); strings.Contains(out, "level=ERROR") {
		t.Errorf("an in-flight refusal was logged at ERROR:\n%s", out)
	}

	// A real failure is still an error in the log, and still says nothing.
	logs.Reset()
	srv.imageNorm.normalize = func(context.Context, imagenorm.Class, []byte) (imagenorm.Result, error) {
		return imagenorm.Result{}, io.ErrUnexpectedEOF
	}
	rec = uploadImageBytes(srv, "/api/v1/me/avatar", "me.jpg", testJPEG(8, 8, "x"), tok)
	if rec.Code != http.StatusInternalServerError || !strings.Contains(logs.String(), "level=ERROR") {
		t.Errorf("unexpected decoder failure = %d, logged at ERROR = %v; want 500 and an ERROR line", rec.Code, strings.Contains(logs.String(), "level=ERROR"))
	}
}
