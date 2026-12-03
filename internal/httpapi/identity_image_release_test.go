package httpapi

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/imagenorm"
	"github.com/vidra/vidra-core/internal/observability"
)

// TestIdentityImagePanicReleasesSlot: a panic inside the normalise wrapper
// (defence in depth: imagenorm recovers its own decoder panics) costs that one
// upload a 500 refusal counted under reason "panic", is logged once at ERROR
// with the panic's type and a stack (never its value), and the account's slot
// is released, so the next upload is admitted rather than refused as in flight.
func TestIdentityImagePanicReleasesSlot(t *testing.T) {
	m := observability.NewMetrics()
	logs := &syncBuf{}
	srv := profileImageServerWith(t, testConfig(), WithMetrics(m), WithLogger(slog.New(slog.NewTextHandler(logs, nil))))
	tok, _ := registerUser(t, srv, `{"username":"ada","email":"ada@example.test","password":"supersecret"}`)
	srv.imageNorm.normalize = func(context.Context, imagenorm.Class, []byte) (imagenorm.Result, error) {
		panic("codec fault")
	}
	logs.Reset()
	rec := uploadImageBytes(srv, "/api/v1/me/avatar", "me.jpg", testJPEG(8, 8, "x"), tok)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("panicking codec: status = %d, want 500; body=%s", rec.Code, rec.Body.String())
	}
	var er ErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &er); err != nil || er.Error.Code != "internal_error" {
		t.Errorf("panicking codec: body = %s, want the internal_error envelope", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "codec fault") {
		t.Errorf("panic value reached the client: %s", rec.Body.String())
	}
	if out := scrapeMetrics(t, m); !strings.Contains(out, `vidra_image_normalize_refused_total{reason="panic"} 1`) {
		t.Errorf("panic not counted under reason=panic\n%s", grepLines(out, "vidra_image_normalize"))
	}
	out := logs.String()
	if n := strings.Count(out, "image normalise panicked"); n != 1 || !strings.Contains(out, "level=ERROR") {
		t.Errorf("want exactly one ERROR 'image normalise panicked' line, got %d:\n%s", n, out)
	}
	if !strings.Contains(out, "panic_type=string") || !strings.Contains(out, "goroutine") {
		t.Errorf("panic log lacks the value's type or a stack:\n%s", out)
	}
	if strings.Contains(out, "codec fault") {
		t.Errorf("panic value was logged:\n%s", out)
	}

	srv.imageNorm.normalize = imagenorm.Normalize
	if rec := uploadImageBytes(srv, "/api/v1/me/avatar", "me.jpg", testJPEG(8, 8, "y"), tok); rec.Code != http.StatusCreated {
		t.Errorf("upload after a panic = %d, want 201 (slot held); body=%s", rec.Code, rec.Body.String())
	}
}

// TestIdentityImageReleaseIdempotent: calling a release twice frees only the
// slot it was issued for — never a later holder's slot for the same account.
func TestIdentityImageReleaseIdempotent(t *testing.T) {
	n := newIdentityImageNorm()
	account := uuid.New()
	first, ok := n.admit(account)
	if !ok {
		t.Fatal("first admit refused")
	}
	first()
	first() // harmless: nothing held

	second, ok := n.admit(account)
	if !ok {
		t.Fatal("second admit refused after release")
	}
	first() // a stale release must not free the second holder's slot
	if _, ok := n.admit(account); ok {
		t.Fatal("stale release over-freed the slot: a concurrent admit succeeded")
	}
	second()
	second()
	if _, ok := n.admit(account); !ok {
		t.Fatal("slot not free after its holder released it")
	}
}
