package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"hash/fnv"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vidra/vidra-core/internal/imagenorm"
	"github.com/vidra/vidra-core/internal/observability"
)

// Real encoder output (cwebp, 16x8, lossless): Go has no WebP encoder.
const testLosslessWebPB64 = "UklGRkgAAABXRUJQVlA4TDsAAAAvD8ABAD8AEIT/bRMCgRQO0wKBxJ/xXJ5/gkmaajtGB+cDTEOykkIKKaSQQgop5P+xDhH9z+dYhqZIAgA="

func testWebP(t testing.TB) []byte {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(testLosslessWebPB64)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func testPixels(w, h int, seed string, alpha uint8) *image.NRGBA {
	hs := fnv.New32a()
	_, _ = hs.Write([]byte(seed))
	s := hs.Sum32()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: uint8(s) + uint8(x), G: uint8(s>>8) + uint8(y), B: uint8(s >> 16), A: alpha})
		}
	}
	return img
}

// testJPEG is a real opaque JPEG whose pixels depend on seed.
func testJPEG(w, h int, seed string) []byte {
	var b bytes.Buffer
	if err := jpeg.Encode(&b, testPixels(w, h, seed, 0xff), nil); err != nil {
		panic(err)
	}
	return b.Bytes()
}

// testPNG is a real PNG with transparency (so it stays a PNG once normalised).
func testPNG(w, h int, seed string) []byte {
	var b bytes.Buffer
	if err := png.Encode(&b, testPixels(w, h, seed, 0x80)); err != nil {
		panic(err)
	}
	return b.Bytes()
}

// uploadImageBytes posts a multipart "file" part carrying data.
func uploadImageBytes(srv *Server, path, filename string, data []byte, token string) *httptest.ResponseRecorder {
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	part, _ := w.CreateFormFile("file", filename)
	_, _ = part.Write(data)
	_ = w.Close()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, path, &body)
	req.Header.Set("Content-Type", w.FormDataContentType())
	if token != "" {
		req.Header.Set("authorization", "Bearer "+token)
	}
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

// TestIdentityImagesAreNormalisedBeforeStorage: what is stored and served is
// the re-encoded image, bounded per kind, with the content type of the bytes
// actually stored — not the upload, and not the type its filename claimed.
func TestIdentityImagesAreNormalisedBeforeStorage(t *testing.T) {
	srv := profileImageServer(t)
	tok, userID := registerUser(t, srv, `{"username":"ada","email":"ada@example.test","password":"supersecret"}`)
	if rec := postJSONAuth(srv, "/api/v1/channels", `{"handle":"ada","display_name":"Ada"}`, tok); rec.Code != http.StatusCreated {
		t.Fatalf("create channel = %d", rec.Code)
	}
	inst := instanceConfigServer(t) // the instance routes need the branding store
	adminTok, _ := registerUser(t, inst, `{"username":"ada","email":"ada@example.test","password":"supersecret"}`)
	// A JPEG carrying a comment segment: metadata must not survive.
	const marker = "PRIVATE-METADATA-4711"
	jpg := testJPEG(1600, 1200, "a")
	seg := []byte{0xFF, 0xFE, 0, 0}
	binary.BigEndian.PutUint16(seg[2:], uint16(len(marker)+2))
	withComment := append(append(append([]byte{}, jpg[:2]...), append(seg, marker...)...), jpg[2:]...)

	for _, tc := range []struct {
		name, post, get, filename string
		data                      []byte
		wantCT                    string
		wantW, wantH              int
	}{
		{"user avatar", "/api/v1/me/avatar", "/api/v1/users/" + userID + "/avatar", "me.jpg", withComment, "image/jpeg", 512, 384},
		// The filename lies about the type; the stored type follows the bytes.
		{"user banner", "/api/v1/me/banner", "/api/v1/users/" + userID + "/banner", "wide.png", testJPEG(4096, 1024, "b"), "image/jpeg", 2048, 512},
		{"channel avatar", "/api/v1/channels/ada/avatar", "/api/v1/channels/ada/avatar", "c.png", testPNG(1024, 1024, "c"), "image/png", 512, 512},
		{"channel banner", "/api/v1/channels/ada/banner", "/api/v1/channels/ada/banner", "c.webp", testWebP(t), "image/jpeg", 16, 8},
		{"instance avatar", "/api/v1/admin/instance-avatar", "/api/v1/instance/avatar", "i.jpg", testJPEG(1024, 1024, "d"), "image/jpeg", 512, 512},
		{"instance banner", "/api/v1/admin/instance-banner", "/api/v1/instance/banner", "i.jpg", testJPEG(3000, 1000, "e"), "image/jpeg", 2048, 683},
		{"instance favicon", "/api/v1/admin/instance-logo/favicon", "/api/v1/instance/logo/favicon", "f.png", testPNG(1024, 1024, "f"), "image/png", 512, 512},
		// The share-card logo keeps a share-card size (1200x630 is the norm).
		{"instance opengraph", "/api/v1/admin/instance-logo/opengraph", "/api/v1/instance/logo/opengraph", "og.jpg", testJPEG(2400, 1260, "g"), "image/jpeg", 1920, 1008},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, tok := srv, tok
			if strings.Contains(tc.name, "instance") {
				srv, tok = inst, adminTok
			}
			rec := uploadImageBytes(srv, tc.post, tc.filename, tc.data, tok)
			if rec.Code != http.StatusCreated {
				t.Fatalf("upload = %d; body=%s", rec.Code, rec.Body.String())
			}
			var iv profileImageView
			_ = json.Unmarshal(rec.Body.Bytes(), &iv)
			g := getPath(srv, tc.get)
			if g.Code != http.StatusOK {
				t.Fatalf("serve = %d", g.Code)
			}
			body := g.Body.Bytes()
			if ct := g.Header().Get("Content-Type"); ct != tc.wantCT || iv.ContentType != tc.wantCT || http.DetectContentType(body) != tc.wantCT {
				t.Errorf("content type: served=%q recorded=%q bytes=%q, want %q", ct, iv.ContentType, http.DetectContentType(body), tc.wantCT)
			}
			if got := g.Header().Get("X-Content-Type-Options"); got != "nosniff" {
				t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
			}
			cfg, _, err := image.DecodeConfig(bytes.NewReader(body))
			if err != nil {
				t.Fatalf("served bytes do not decode: %v", err)
			}
			if cfg.Width != tc.wantW || cfg.Height != tc.wantH {
				t.Errorf("stored dimensions = %dx%d, want %dx%d", cfg.Width, cfg.Height, tc.wantW, tc.wantH)
			}
			if iv.SizeBytes != int64(len(body)) {
				t.Errorf("recorded size = %d, stored %d", iv.SizeBytes, len(body))
			}
			if bytes.Contains(body, []byte(marker)) {
				t.Error("upload metadata survived into the stored image")
			}
		})
	}
}

// TestIdentityImageRefusals: each imagenorm sentinel has one status, a
// Retry-After where a retry can help, a refusal count, and a body that never
// carries the internal error text.
func TestIdentityImageRefusals(t *testing.T) {
	m := observability.NewMetrics()
	srv := profileImageServerWith(t, testConfig(), WithMetrics(m))
	tok, _ := registerUser(t, srv, `{"username":"ada","email":"ada@example.test","password":"supersecret"}`)
	var next error
	srv.imageNorm.normalize = func(context.Context, imagenorm.Class, []byte) (imagenorm.Result, error) {
		return imagenorm.Result{}, next
	}
	for _, tc := range []struct {
		err        error
		status     int
		retryAfter bool
		reason     string
	}{
		{errors.Join(imagenorm.ErrTooLarge, errors.New("internal detail")), http.StatusRequestEntityTooLarge, false, "too_large"},
		{errors.Join(imagenorm.ErrUnsupported, errors.New("internal detail")), http.StatusUnsupportedMediaType, false, "unsupported"},
		{imagenorm.ErrBusy, http.StatusServiceUnavailable, true, "busy"},
		{errors.New("internal detail"), http.StatusInternalServerError, false, "error"},
	} {
		next = tc.err
		rec := uploadImageBytes(srv, "/api/v1/me/avatar", "me.jpg", testJPEG(8, 8, "x"), tok)
		if rec.Code != tc.status {
			t.Errorf("%v: status = %d, want %d", tc.err, rec.Code, tc.status)
		}
		if got := rec.Header().Get("Retry-After") != ""; got != tc.retryAfter {
			t.Errorf("%v: Retry-After present = %v, want %v", tc.err, got, tc.retryAfter)
		}
		if b := rec.Body.String(); strings.Contains(b, "imagenorm") || strings.Contains(b, "internal detail") {
			t.Errorf("%v: body leaks the internal error: %s", tc.err, b)
		}
		var er ErrorResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &er); err != nil || er.Error.Code == "" {
			t.Errorf("%v: not the error envelope: %s", tc.err, rec.Body.String())
		}
		if out := scrapeMetrics(t, m); !strings.Contains(out, `vidra_image_normalize_refused_total{reason="`+tc.reason+`"} 1`) {
			t.Errorf("%v: refusal not counted as %q\n%s", tc.err, tc.reason, grepLines(out, "vidra_image_normalize"))
		}
	}
	if g := getPath(srv, "/api/v1/users/00000000-0000-0000-0000-000000000000/avatar"); g.Code != http.StatusNotFound {
		t.Errorf("a refused upload must store nothing")
	}
}

func scrapeMetrics(t *testing.T, m *observability.Metrics) string {
	t.Helper()
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return rec.Body.String()
}

func grepLines(s, sub string) string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if strings.Contains(l, sub) {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

// TestIdentityImageUndecodable: the real decoder's verdicts, end to end. The
// route's answer for "not an image we accept" has always been 415.
func TestIdentityImageUndecodable(t *testing.T) {
	srv := profileImageServer(t)
	tok, userID := registerUser(t, srv, `{"username":"ada","email":"ada@example.test","password":"supersecret"}`)
	good := testPNG(64, 64, "p")
	animated := testWebP(t)
	// A VP8X header with the animation flag set, in front of the same bitstream.
	vp8x := append([]byte("VP8X\x0a\x00\x00\x00\x02\x00\x00\x00\x0f\x00\x00\x07\x00\x00"), animated[12:]...)
	animated = append([]byte("RIFF\x00\x00\x00\x00WEBP"), vp8x...)
	binary.LittleEndian.PutUint32(animated[4:], uint32(len(animated)-8))
	for name, data := range map[string][]byte{
		"truncated png":   good[:len(good)/2],
		"text named .png": []byte("not an image"),
		"gif":             []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;"),
		"animated webp":   animated,
		"empty":           {},
	} {
		if rec := uploadImageBytes(srv, "/api/v1/me/avatar", "me.png", data, tok); rec.Code != http.StatusUnsupportedMediaType {
			t.Errorf("%s: status = %d, want 415; body=%s", name, rec.Code, rec.Body.String())
		}
	}
	if g := getPath(srv, "/api/v1/users/"+userID+"/avatar"); g.Code != http.StatusNotFound {
		t.Errorf("avatar after refused uploads = %d, want 404", g.Code)
	}
}

// TestIdentityImageBodyCap: the cap is on the request body, so an oversized
// upload is refused before the multipart parser buffers it — whatever the
// instance's general body limit is set to.
func TestIdentityImageBodyCap(t *testing.T) {
	cfg := testConfig()
	cfg.HTTPBodyLimit = "1G" // an operator who raised the general limit
	srv := profileImageServerWith(t, cfg)
	tok, _ := registerUser(t, srv, `{"username":"ada","email":"ada@example.test","password":"supersecret"}`)
	var calls atomic.Int32
	srv.imageNorm.normalize = func(context.Context, imagenorm.Class, []byte) (imagenorm.Result, error) {
		calls.Add(1)
		return imagenorm.Result{}, imagenorm.ErrUnsupported
	}
	post := func(body io.Reader, contentType string, length int64) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/me/banner", body)
		req.ContentLength = length
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("authorization", "Bearer "+tok)
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}
	multipartOf := func(n int) (*bytes.Buffer, string) {
		var body bytes.Buffer
		w := multipart.NewWriter(&body)
		part, _ := w.CreateFormFile("file", "big.jpg")
		_, _ = part.Write(make([]byte, n))
		_ = w.Close()
		return &body, w.FormDataContentType()
	}

	// Declared too large: refused from the header, the body never read.
	unread := &countingReader{}
	if rec := post(unread, "multipart/form-data; boundary=x", maxIdentityImageBytes+identityImageFormOverhead+1); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("declared oversize = %d, want 413", rec.Code)
	}
	if unread.n != 0 {
		t.Errorf("read %d body bytes of a request refused by its declared length", unread.n)
	}
	// Undeclared (chunked) and too large: refused while reading, still 413.
	body, ct := multipartOf(maxIdentityImageBytes + identityImageFormOverhead + 1)
	if rec := post(body, ct, -1); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("undeclared oversize = %d, want 413; body=%s", rec.Code, rec.Body.String())
	}
	// A file part over the per-image cap inside an allowed body.
	body, ct = multipartOf(maxIdentityImageBytes + 1)
	if rec := post(body, ct, int64(body.Len())); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversize part = %d, want 413", rec.Code)
	}
	if calls.Load() != 0 {
		t.Errorf("an oversized upload reached the decoder %d times", calls.Load())
	}
	// At the cap: allowed through to the decoder.
	body, ct = multipartOf(maxIdentityImageBytes)
	if rec := post(body, ct, int64(body.Len())); rec.Code != http.StatusUnsupportedMediaType || calls.Load() != 1 {
		t.Errorf("at-cap upload = %d (decoder calls %d), want 415 from the decoder", rec.Code, calls.Load())
	}
}

type countingReader struct{ n int }

func (c *countingReader) Read(p []byte) (int, error) { c.n += len(p); return len(p), nil }

// TestIdentityImageBoundedWait: the decoder is asked with a deadline, so a
// full budget answers 503 + Retry-After instead of holding the connection.
func TestIdentityImageBoundedWait(t *testing.T) {
	srv := profileImageServer(t)
	tok, _ := registerUser(t, srv, `{"username":"ada","email":"ada@example.test","password":"supersecret"}`)
	srv.imageNorm.wait = 30 * time.Millisecond
	var deadline time.Duration
	srv.imageNorm.normalize = func(ctx context.Context, _ imagenorm.Class, _ []byte) (imagenorm.Result, error) {
		if d, ok := ctx.Deadline(); ok {
			deadline = time.Until(d)
		}
		<-ctx.Done() // what a full budget does: wait until the caller gives up
		return imagenorm.Result{}, imagenorm.ErrBusy
	}
	start := time.Now()
	rec := uploadImageBytes(srv, "/api/v1/me/avatar", "me.jpg", testJPEG(8, 8, "x"), tok)
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Errorf("busy = %d Retry-After=%q, want 503 with Retry-After", rec.Code, rec.Header().Get("Retry-After"))
	}
	if deadline <= 0 || deadline > 30*time.Millisecond {
		t.Errorf("decoder deadline = %v, want within the 30ms wait", deadline)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("request held for %v", took)
	}
	if w := newServerDefaults(t).imageNorm.wait; w <= 0 || w > 5*time.Second {
		t.Errorf("default wait = %v, want a few seconds", w)
	}
}

func newServerDefaults(t *testing.T) *Server { return profileImageServer(t) }

// TestIdentityImageOneInFlightPerAccount: a second upload by the same account
// while its first is still being decoded is refused (429 + Retry-After), on any
// of the identity-image routes; another account is unaffected; the slot is
// released when the first finishes.
func TestIdentityImageOneInFlightPerAccount(t *testing.T) {
	m := observability.NewMetrics()
	srv := profileImageServerWith(t, testConfig(), WithMetrics(m))
	adaTok, _ := registerUser(t, srv, `{"username":"ada","email":"ada@example.test","password":"supersecret"}`)
	bobTok, _ := registerUser(t, srv, `{"username":"bob","email":"bob@example.test","password":"supersecret"}`)
	if rec := postJSONAuth(srv, "/api/v1/channels", `{"handle":"ada","display_name":"Ada"}`, adaTok); rec.Code != http.StatusCreated {
		t.Fatalf("create channel = %d", rec.Code)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	srv.imageNorm.normalize = func(ctx context.Context, c imagenorm.Class, src []byte) (imagenorm.Result, error) {
		if first.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
		return imagenorm.Normalize(ctx, c, src)
	}
	done := make(chan int, 1)
	go func() { done <- uploadImageBytes(srv, "/api/v1/me/avatar", "me.jpg", testJPEG(8, 8, "1"), adaTok).Code }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the upload never reached the decoder")
	}

	for _, path := range []string{"/api/v1/me/avatar", "/api/v1/me/banner", "/api/v1/channels/ada/avatar"} {
		rec := uploadImageBytes(srv, path, "me.jpg", testJPEG(8, 8, "2"), adaTok)
		if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
			t.Errorf("%s while one is in flight = %d Retry-After=%q, want 429 with Retry-After", path, rec.Code, rec.Header().Get("Retry-After"))
		}
	}
	if rec := uploadImageBytes(srv, "/api/v1/me/avatar", "me.jpg", testJPEG(8, 8, "3"), bobTok); rec.Code != http.StatusCreated {
		t.Errorf("another account = %d, want 201", rec.Code)
	}
	close(release)
	if code := <-done; code != http.StatusCreated {
		t.Errorf("first upload = %d, want 201", code)
	}
	if rec := uploadImageBytes(srv, "/api/v1/me/avatar", "me.jpg", testJPEG(8, 8, "4"), adaTok); rec.Code != http.StatusCreated {
		t.Errorf("after the first finished = %d, want 201 (slot not released)", rec.Code)
	}
	if out := scrapeMetrics(t, m); !strings.Contains(out, `vidra_image_normalize_refused_total{reason="account_in_flight"} 3`) {
		t.Errorf("in-flight refusals not counted\n%s", grepLines(out, "vidra_image_normalize"))
	}
}
