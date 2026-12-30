package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/vidra/vidra-core/internal/auth"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

type captureFingerprints struct{ kinds [][]string }

func (f *captureFingerprints) RecordAccountFingerprints(_ context.Context, a sqlcgen.RecordAccountFingerprintsParams) error {
	f.kinds = append(f.kinds, a.Kinds)
	return nil
}
func (*captureFingerprints) ListFingerprintBackfill(context.Context) ([]sqlcgen.ListFingerprintBackfillRow, error) {
	return nil, nil
}
func (*captureFingerprints) PruneAccountFingerprints(context.Context, sqlcgen.PruneAccountFingerprintsParams) (int64, error) {
	return 0, nil
}

// The address and device must reach the service from the routes themselves, and
// a sign-up must leave the device cookie the next sign-in is matched by.
func TestSignUpAndSignInRecordFingerprints(t *testing.T) {
	f := &captureFingerprints{}
	issuer := auth.NewTokenIssuer("test-secret-test-secret-test-secret-0", "vidra", "vidra", 15*time.Minute)
	svc := auth.NewService(newAuthFakeRepo(), issuer, time.Hour, auth.WithFingerprints(f, []byte("s")))
	srv := New(testConfig(), nil, nil, WithAuthService(svc, 15*time.Minute))
	post := func(path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		req.RemoteAddr = "203.0.113.7:4000"
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}
	rec := post("/api/v1/auth/register", `{"username":"ada","email":"ada@example.test","password":"supersecret"}`)
	if rec.Code != http.StatusCreated || !strings.Contains(strings.Join(rec.Header().Values("Set-Cookie"), ";"), deviceCookieName+"=") {
		t.Fatalf("register = %d, cookies %v", rec.Code, rec.Header().Values("Set-Cookie"))
	}
	if rec := post("/api/v1/auth/login", `{"identifier":"ada","password":"supersecret"}`); rec.Code != http.StatusOK {
		t.Fatalf("login = %d %s", rec.Code, rec.Body)
	}
	if len(f.kinds) != 2 {
		t.Fatalf("recorded %d times, want 2", len(f.kinds))
	}
	for _, k := range f.kinds {
		if strings.Join(k, ",") != "device,address,network" {
			t.Errorf("recorded kinds %v", k)
		}
	}
}
