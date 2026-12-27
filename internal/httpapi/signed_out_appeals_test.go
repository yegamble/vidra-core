package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vidra/vidra-core/internal/admin"
	"github.com/vidra/vidra-core/internal/auth"
	"github.com/vidra/vidra-core/internal/ratelimit"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

const umaLogin = `{"email":"uma@example.test","password":"supersecret"}`

// refusedLogin signs uma in and returns the refusal.
func refusedLogin(t *testing.T, f *modFixture) ErrorBody {
	t.Helper()
	rec := sendJSONAuth(f.env.srv, http.MethodPost, "/api/v1/auth/login", umaLogin, "")
	var out ErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != 403 {
		t.Fatalf("login = %d %s", rec.Code, rec.Body.String())
	}
	return out.Error
}

func lookupAppeal(f *modFixture, token string) *httptest.ResponseRecorder {
	return sendJSONAuth(f.env.srv, http.MethodPost, "/api/v1/auth/appeals/lookup", `{"token":"`+token+`"}`, "")
}

func TestLockedOutHolderAppealsWithoutASession(t *testing.T) {
	for _, tc := range []struct{ kind, body, code string }{
		{"suspension", `{"kind":"suspension","reason":"cool off","internal_note":"third time","duration_seconds":3600}`, "account_suspended"},
		{"ban", `{"kind":"ban","reason":"spam","internal_note":"third time"}`, "account_banned"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			f := newModFixture(t)
			if got := sanction(f, f.ada, f.umaID, tc.body); got != 204 {
				t.Fatalf("sanction = %d", got)
			}
			refused := refusedLogin(t, f)
			if refused.Code != tc.code || refused.AppealToken == "" {
				t.Fatalf("refusal = %+v", refused)
			}
			if tc.kind == "ban" && refused.BanReason != "spam" {
				t.Errorf("ban reason = %q", refused.BanReason)
			}
			if len(f.mailer.sanctions) != 1 || f.mailer.sanctions[0].AppealToken == "" {
				t.Fatalf("mailed %+v, want one notice with a link", f.mailer.sanctions)
			}
			// Either link does the job; the mailed one files it.
			rec := lookupAppeal(f, refused.AppealToken)
			if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"kind":"`+tc.kind+`"`) || strings.Contains(rec.Body.String(), "third time") {
				t.Fatalf("lookup = %d %s", rec.Code, rec.Body.String())
			}
			file := `{"token":"` + f.mailer.sanctions[0].AppealToken + `","message":"it was not me"}`
			if got := f.post("", "/api/v1/auth/appeals", file); got != 204 {
				t.Fatalf("appeal = %d", got)
			}
			if got := f.post("", "/api/v1/auth/appeals", file); got != 409 {
				t.Errorf("second appeal = %d, want 409", got)
			}
			q := appealQueue(t, f, f.mo, "")
			if len(q) != 1 || q[0].Message != "it was not me" {
				t.Fatalf("queue = %+v", q)
			}
			if got := f.post(f.mo, "/api/v1/admin/appeals/"+q[0].ID+"/decision", `{"decision":"accept","reply":"sorry"}`); got != 204 {
				t.Fatalf("decide = %d", got)
			}
			if body := lookupAppeal(f, refused.AppealToken).Body.String(); !strings.Contains(body, `"accepted"`) || !strings.Contains(body, "sorry") {
				t.Errorf("after accept = %s", body)
			}
			if got := f.post("", "/api/v1/auth/login", umaLogin); got != 200 {
				t.Errorf("login after accept = %d", got)
			}
			ev := findAudit(auditEvents(t, f.env.logs), "account.appeal", "success")
			if ev == nil || !strings.Contains(ev["reason"].(string), "via=link") {
				t.Errorf("audit = %v, want via=link", ev)
			}
			for _, secret := range []string{refused.AppealToken, "it was not me"} {
				if strings.Contains(f.env.logs.String(), secret) {
					t.Error("the token or the message reached the log")
				}
			}
		})
	}
}

// The link opens one action and nothing else, and no other token opens it.
func TestAppealTokenOpensNothingElse(t *testing.T) {
	f := newModFixture(t)
	sanction(f, f.ada, f.umaID, `{"kind":"suspension","reason":"r","duration_seconds":3600}`)
	token := refusedLogin(t, f).AppealToken
	if rec := sendJSONAuth(f.env.srv, http.MethodGet, "/api/v1/auth/me", "", token); rec.Code != 401 {
		t.Errorf("as an access token = %d, want 401", rec.Code)
	}
	if got := f.post("", "/api/v1/auth/mfa/challenge", `{"mfa_token":"`+token+`","code":"123456"}`); got < 400 {
		t.Errorf("as an mfa token = %d", got)
	}
	for name, bad := range map[string]string{"access token": f.ada, "garbage": "x.y.z", "tampered": token + "x"} {
		if got := lookupAppeal(f, bad).Code; got != 400 {
			t.Errorf("lookup with %s = %d, want 400", name, got)
		}
		if got := f.post("", "/api/v1/auth/appeals", `{"token":"`+bad+`","message":"m"}`); got != 400 {
			t.Errorf("appeal with %s = %d, want 400", name, got)
		}
	}
	for body, want := range map[string]int{`{"message":"m"}`: 422, `{"token":"` + token + `","message":" "}`: 422} {
		if got := f.post("", "/api/v1/auth/appeals", body); got != want {
			t.Errorf("%s = %d, want %d", body, got, want)
		}
	}
	// Replaced by a ban: the old link shows it is over and cannot appeal the ban.
	sanction(f, f.ada, f.umaID, `{"kind":"ban","reason":"worse"}`)
	if got := f.post("", "/api/v1/auth/appeals", `{"token":"`+token+`","message":"m"}`); got != 409 {
		t.Errorf("appeal against an ended suspension = %d, want 409", got)
	}
	if body := lookupAppeal(f, token).Body.String(); strings.Contains(body, "worse") || !strings.Contains(body, `"in_force":false`) {
		t.Errorf("old link shows %s", body)
	}
}

func TestLoginRefusalStaysGenericWithoutABan(t *testing.T) {
	f := newModFixture(t)
	repo := f.env.authRepo
	u := repo.users["uma@example.test"]
	u.IsActive = false
	repo.users["uma@example.test"] = u
	if got := refusedLogin(t, f); got.Code != "forbidden" || got.AppealToken != "" {
		t.Errorf("closed without a ban = %+v", got)
	}
	// A ban by a version that kept no history: explained, with nothing to appeal.
	_ = repo.UpsertUserBan(t.Context(), sqlcgen.UpsertUserBanParams{UserID: u.ID, Reason: "old"})
	if got := refusedLogin(t, f); got.Code != "account_banned" || got.BanReason != "old" || got.AppealToken != "" {
		t.Errorf("ban without history = %+v", got)
	}
	u.DeletedAt = pgtype.Timestamptz{Time: u.CreatedAt, Valid: true}
	repo.users["uma@example.test"] = u
	if got := refusedLogin(t, f); got.Code != "forbidden" || got.BanReason != "" {
		t.Errorf("deleted = %+v", got)
	}
	wrong := sendJSONAuth(f.env.srv, http.MethodPost, "/api/v1/auth/login", `{"email":"uma@example.test","password":"wrong-password"}`, "")
	if wrong.Code != 401 || strings.Contains(wrong.Body.String(), "ban") {
		t.Errorf("wrong password = %d %s", wrong.Code, wrong.Body.String())
	}
}

// The account editor bans too, and must mail the same link.
func TestBanFromTheAccountEditorMailsALink(t *testing.T) {
	f := newModFixture(t)
	if rec := patchUser(f.env, f.ada, f.umaID, `{"is_active":false,"ban_reason":"spam"}`); rec.Code != 200 {
		t.Fatalf("ban = %d", rec.Code)
	}
	if len(f.mailer.sanctions) != 1 {
		t.Fatalf("mailed %+v", f.mailer.sanctions)
	}
	rec := lookupAppeal(f, f.mailer.sanctions[0].AppealToken)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), f.env.authRepo.sanctions[0].ID.String()) {
		t.Errorf("lookup = %d %s", rec.Code, rec.Body.String())
	}
}

func TestAppealTokenRoutesShareTheStrictAuthLimit(t *testing.T) {
	for _, path := range []string{"/api/v1/auth/appeals/lookup", "/api/v1/auth/appeals"} {
		repo := newAuthFakeRepo()
		srv := New(testConfig(), nil, nil,
			WithAuthService(auth.NewService(repo, auth.NewTokenIssuer("test-secret-test-secret-test-secret-0", "vidra", "vidra", time.Minute), time.Hour), time.Minute),
			WithAdminService(admin.NewService(repo)),
			WithAuthRateLimiter(ratelimit.NewLimiter(&fakeCounter{}, 1, time.Minute)))
		for i, want := range []int{400, 429} {
			if got := postTo(srv, path, `{"token":"guess","message":"m"}`).Code; got != want {
				t.Errorf("%s request %d = %d, want %d", path, i+1, got, want)
			}
		}
	}
}
