package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/imagenorm"
	"github.com/vidra/vidra-core/internal/observability"
)

// TestIdentityImagePanicReleasesSlot: a codec that panics inside the
// normalise wrapper costs that one upload the same answer as any other codec
// failure (the "error" refusal: 500, counted), and the account's slot is released, so the next upload
// is admitted rather than refused as still in flight.
func TestIdentityImagePanicReleasesSlot(t *testing.T) {
	m := observability.NewMetrics()
	srv := profileImageServerWith(t, testConfig(), WithMetrics(m))
	tok, _ := registerUser(t, srv, `{"username":"ada","email":"ada@example.test","password":"supersecret"}`)
	srv.imageNorm.normalize = func(context.Context, imagenorm.Class, []byte) (imagenorm.Result, error) {
		panic("codec fault")
	}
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
	if out := scrapeMetrics(t, m); !strings.Contains(out, `vidra_image_normalize_refused_total{reason="error"} 1`) {
		t.Errorf("panic not counted as an error refusal\n%s", grepLines(out, "vidra_image_normalize"))
	}

	srv.imageNorm.normalize = imagenorm.Normalize
	if rec := uploadImageBytes(srv, "/api/v1/me/avatar", "me.jpg", testJPEG(8, 8, "y"), tok); rec.Code != http.StatusCreated {
		t.Errorf("upload after a panic = %d, want 201 (slot leaked); body=%s", rec.Code, rec.Body.String())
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
