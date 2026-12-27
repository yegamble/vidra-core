package httpapi

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/vidra/vidra-core/internal/ratelimit"
)

// Every claim takes a single-use key from each of the other person's devices,
// and a device only tops its keys up while it is online. So one account may
// claim from one person only so often; the budget is per caller AND per
// target, so it never stands between a caller and anyone else.
func TestKeyClaimsAreLimitedPerCallerAndTarget(t *testing.T) {
	limit := ratelimit.NewLimiter(ratelimit.NewMemoryCounter(), 2, time.Hour)
	srv, _, _, _, _ := videoServerFullWith(t, testConfig(), []Option{WithE2EEClaimRateLimiter(limit)})
	adaTok, adaID := registerAndUser(t, srv, `{"username":"ada","email":"ada@example.test","password":"supersecret"}`)
	bobTok, bobID := registerAndUser(t, srv, `{"username":"bob","email":"bob@example.test","password":"supersecret"}`)
	carolTok, carolID := registerAndUser(t, srv, `{"username":"carol","email":"carol@example.test","password":"supersecret"}`)
	registerE2EEDevice(t, srv, adaTok, "ada-laptop")
	bobDev := registerE2EEDevice(t, srv, bobTok, "bob-phone")
	registerE2EEDevice(t, srv, carolTok, "carol-phone")
	uploadOTKs(t, srv, bobTok, bobDev, 5)
	for _, peer := range []string{bobID, carolID} {
		if rec := sendJSONAuth(srv, http.MethodPost, "/api/v1/conversations", `{"recipient_id":"`+peer+`","encrypted":true}`, adaTok); rec.Code != http.StatusCreated {
			t.Fatalf("start encrypted = %d; body=%s", rec.Code, rec.Body.String())
		}
	}
	claim := func(token, target string) int {
		t.Helper()
		return sendJSONAuth(srv, http.MethodPost, "/api/v1/users/"+target+"/e2ee/claim", "", token).Code
	}
	left := func() int64 {
		t.Helper()
		var n struct {
			Count int64 `json:"count"`
		}
		_ = json.Unmarshal(getWithAuth(srv, "/api/v1/e2ee/devices/"+bobDev+"/one-time-keys/count", bobTok).Body.Bytes(), &n)
		return n.Count
	}

	for i := 1; i <= 2; i++ {
		if code := claim(adaTok, bobID); code != http.StatusOK {
			t.Fatalf("claim %d within the budget = %d, want 200", i, code)
		}
	}
	rec := sendJSONAuth(srv, http.MethodPost, "/api/v1/users/"+bobID+"/e2ee/claim", "", adaTok)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("claim over the budget = %d (Retry-After %q), want 429 with Retry-After", rec.Code, rec.Header().Get("Retry-After"))
	}
	if n := left(); n != 3 {
		t.Fatalf("bob has %d keys left, want 3: the refused claim must not take one", n)
	}
	// The budget is ada's for bob alone.
	for name, code := range map[string]int{
		"ada claiming from carol":       claim(adaTok, carolID),
		"ada claiming her own devices'": claim(adaTok, adaID),
		"bob claiming from ada":         claim(bobTok, adaID),
	} {
		if code != http.StatusOK {
			t.Errorf("%s = %d, want 200", name, code)
		}
	}
}
