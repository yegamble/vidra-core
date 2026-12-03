package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/vidra/vidra-core/internal/imagenorm"
)

// TestIdentityImageUploadsRateLimitedPerUser: every identity-image upload route
// (account, channel and instance images) draws on ONE per-user budget; past it
// the upload is the standard 429 rate_limited envelope with Retry-After, and
// another user's budget is untouched. Admins are not exempt.
func TestIdentityImageUploadsRateLimitedPerUser(t *testing.T) {
	srv := profileImageServer(t)
	adaTok, _ := registerUser(t, srv, `{"username":"ada","email":"ada@example.test","password":"supersecret"}`)
	bobTok, _ := registerUser(t, srv, `{"username":"bob","email":"bob@example.test","password":"supersecret"}`)
	if rec := postJSONAuth(srv, "/api/v1/channels", `{"handle":"ada","display_name":"Ada"}`, adaTok); rec.Code != http.StatusCreated {
		t.Fatalf("create channel = %d", rec.Code)
	}
	paths := []string{"/api/v1/me/avatar", "/api/v1/me/banner", "/api/v1/channels/ada/avatar", "/api/v1/channels/ada/banner"}
	for i := 0; i < defaultIdentityImageRateLimit; i++ {
		path := paths[i%len(paths)]
		if rec := uploadImageBytes(srv, path, "me.jpg", testJPEG(8, 8, fmt.Sprint(i)), adaTok); rec.Code != http.StatusCreated {
			t.Fatalf("upload %d to %s = %d, want 201 (within budget); body=%s", i+1, path, rec.Code, rec.Body.String())
		}
	}
	for _, path := range paths {
		rec := uploadImageBytes(srv, path, "me.jpg", testJPEG(8, 8, "over"), adaTok)
		if rec.Code != http.StatusTooManyRequests {
			t.Errorf("%s over budget = %d, want 429", path, rec.Code)
			continue
		}
		if rec.Header().Get("Retry-After") == "" {
			t.Errorf("%s over budget: no Retry-After", path)
		}
		var er ErrorResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &er); err != nil || er.Error.Code != "rate_limited" {
			t.Errorf("%s over budget: body = %s, want the rate_limited envelope", path, rec.Body.String())
		}
	}
	if rec := uploadImageBytes(srv, "/api/v1/me/avatar", "me.jpg", testJPEG(8, 8, "bob"), bobTok); rec.Code != http.StatusCreated {
		t.Errorf("another user = %d, want 201 (own budget)", rec.Code)
	}

	// Instance images: the admin who sets them is not exempt.
	inst := instanceConfigServer(t) // the instance routes need the branding store
	adminTok, _ := registerUser(t, inst, `{"username":"ada","email":"ada@example.test","password":"supersecret"}`)
	for i := 0; i < defaultIdentityImageRateLimit; i++ {
		if rec := uploadImageBytes(inst, "/api/v1/admin/instance-avatar", "i.jpg", testJPEG(8, 8, fmt.Sprint(i)), adminTok); rec.Code != http.StatusCreated {
			t.Fatalf("instance upload %d = %d, want 201 (within budget); body=%s", i+1, rec.Code, rec.Body.String())
		}
	}
	if rec := uploadImageBytes(inst, "/api/v1/admin/instance-banner", "i.jpg", testJPEG(8, 8, "over"), adminTok); rec.Code != http.StatusTooManyRequests {
		t.Errorf("admin over budget = %d, want 429", rec.Code)
	}
}

// TestIdentityImageRateLimitHonoursSwitch: with RATE_LIMIT_ENABLED off the
// per-user upload budget is off too, like every other configured limit.
func TestIdentityImageRateLimitHonoursSwitch(t *testing.T) {
	cfg := testConfig()
	cfg.RateLimitEnabled = false
	srv := profileImageServerWith(t, cfg)
	tok, _ := registerUser(t, srv, `{"username":"ada","email":"ada@example.test","password":"supersecret"}`)
	for i := 0; i <= defaultIdentityImageRateLimit+1; i++ {
		if rec := uploadImageBytes(srv, "/api/v1/me/avatar", "me.jpg", testJPEG(8, 8, fmt.Sprint(i)), tok); rec.Code != http.StatusCreated {
			t.Fatalf("upload %d with rate limiting disabled = %d, want 201", i+1, rec.Code)
		}
	}
}

// TestIdentityImageWaitEndsWithRequest: the wait for the shared decode budget
// is bounded by the request's own context, not only by the fixed wait, so an
// abandoned request frees its goroutine and the account's slot promptly.
func TestIdentityImageWaitEndsWithRequest(t *testing.T) {
	srv := profileImageServer(t)
	tok, _ := registerUser(t, srv, `{"username":"ada","email":"ada@example.test","password":"supersecret"}`)
	srv.imageNorm.wait = time.Hour
	entered := make(chan struct{})
	srv.imageNorm.normalize = func(ctx context.Context, _ imagenorm.Class, _ []byte) (imagenorm.Result, error) {
		close(entered)
		<-ctx.Done() // stands in for a decode budget that never frees
		return imagenorm.Result{}, imagenorm.ErrBusy
	}
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	part, _ := w.CreateFormFile("file", "me.jpg")
	_, _ = part.Write(testJPEG(8, 8, "x"))
	_ = w.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/me/avatar", &body).WithContext(ctx)
	req.Header.Set("Content-Type", w.FormDataContentType())
	req.Header.Set("authorization", "Bearer "+tok)
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.Handler().ServeHTTP(httptest.NewRecorder(), req)
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the upload never reached the decoder")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the upload kept waiting after its request was cancelled")
	}
	srv.imageNorm.normalize = imagenorm.Normalize
	if rec := uploadImageBytes(srv, "/api/v1/me/avatar", "me.jpg", testJPEG(8, 8, "y"), tok); rec.Code != http.StatusCreated {
		t.Errorf("upload after a cancelled one = %d, want 201 (slot not released)", rec.Code)
	}
}
