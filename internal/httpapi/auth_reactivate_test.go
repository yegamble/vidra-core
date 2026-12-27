package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vidra/vidra-core/internal/auth"
	"github.com/vidra/vidra-core/internal/observability"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// reactivateEnv is the account environment with self-reactivation wired: the
// auth service shares the admin service's user map, so a staff ban through
// PATCH /admin/users is observable from POST /auth/reactivate.
func reactivateEnv(t *testing.T, extra ...Option) (*accountEnv, string) {
	t.Helper()
	env := newAccountEnv(t, extra...)
	issuer := auth.NewTokenIssuer("test-secret-test-secret-test-secret-0", "vidra", "vidra", 15*time.Minute)
	env.srv.authsvc = auth.NewService(env.authRepo, issuer, 720*time.Hour, auth.WithSelfReactivation(env.authRepo))
	owner := claimOwnerIn(t, env, "mona")
	return env, owner
}

const (
	adaCreds      = `{"identifier":"ada@example.test","password":"supersecret"}`
	adaWrongCreds = `{"identifier":"ada@example.test","password":"not-the-password"}`
)

// selfDeactivate registers ada and has her close her own account.
func selfDeactivate(t *testing.T, env *accountEnv) (authResponse, uuid.UUID) {
	t.Helper()
	reg := registerTokens(t, env.srv, `{"username":"ada","email":"ada@example.test","password":"supersecret"}`)
	if rec := sendJSONAuth(env.srv, http.MethodPost, "/api/v1/auth/me/deactivate", `{"password":"supersecret"}`, reg.Token); rec.Code != http.StatusNoContent {
		t.Fatalf("deactivate = %d; body=%s", rec.Code, rec.Body.String())
	}
	return reg, env.authRepo.users["ada@example.test"].ID
}

func errorEnvelope(t *testing.T, rec *httptest.ResponseRecorder) (code, message string) {
	t.Helper()
	var body ErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("error body %q: %v", rec.Body.String(), err)
	}
	return body.Error.Code, body.Error.Message
}

// assertSameAnswer: two responses agree on status, code and message — the
// whole body bar the per-request id.
func assertSameAnswer(t *testing.T, what string, got, want *httptest.ResponseRecorder) {
	t.Helper()
	gc, gm := errorEnvelope(t, got)
	wc, wm := errorEnvelope(t, want)
	if got.Code != want.Code || gc != wc || gm != wm {
		t.Fatalf("%s = %d %s %q, want %d %s %q", what, got.Code, gc, gm, want.Code, wc, wm)
	}
}

func TestReactivateRestoresASelfDeactivatedAccount(t *testing.T) {
	env, _ := reactivateEnv(t)
	reg, adaID := selfDeactivate(t, env)

	// Login: the generic refusal is replaced by the hint ONLY with the right password.
	wrong := postTo(env.srv, "/api/v1/auth/login", adaWrongCreds)
	if c, _ := errorEnvelope(t, wrong); wrong.Code != http.StatusUnauthorized || c != "unauthorized" {
		t.Fatalf("login with a wrong password = %d %s, want the flat 401", wrong.Code, c)
	}
	hint := postTo(env.srv, "/api/v1/auth/login", adaCreds)
	if c, _ := errorEnvelope(t, hint); hint.Code != http.StatusForbidden || c != "account_deactivated_self" {
		t.Fatalf("login with the password = %d %s, want 403 account_deactivated_self", hint.Code, c)
	}

	rec := postTo(env.srv, "/api/v1/auth/reactivate", adaCreds)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("reactivate = %d; body=%s", rec.Code, rec.Body.String())
	}
	if rec.Body.Len() != 0 || len(rec.Result().Cookies()) != 0 || rec.Header().Get("Set-Cookie") != "" {
		t.Fatalf("reactivate must issue no session: body=%q cookies=%v", rec.Body.String(), rec.Result().Cookies())
	}
	if !env.authRepo.users["ada@example.test"].IsActive {
		t.Fatal("the account must be active again")
	}

	// The sessions from before the deactivation stay dead.
	if me := getWithAuth(env.srv, "/api/v1/auth/me", reg.Token); me.Code != http.StatusUnauthorized {
		t.Fatalf("old access token after reactivation: /me = %d, want 401", me.Code)
	}
	if r := postTo(env.srv, "/api/v1/auth/refresh", `{"refresh_token":"`+reg.RefreshToken+`"}`); r.Code != http.StatusUnauthorized {
		t.Fatalf("old refresh token after reactivation = %d, want 401", r.Code)
	}
	// Signing in is the ordinary login.
	if tok := loginToken(t, env.srv, "ada@example.test", "supersecret"); tok == "" {
		t.Fatal("login after reactivation returned no token")
	}

	// Again: the same success, nothing changes.
	if again := postTo(env.srv, "/api/v1/auth/reactivate", adaCreds); again.Code != http.StatusNoContent {
		t.Fatalf("second reactivate = %d, want the idempotent 204", again.Code)
	}

	events := auditEvents(t, env.logs)
	ok := findAudit(events, observability.ActionAccountReactivate, observability.ResultSuccess)
	if ok == nil || ok["actor_id"] != adaID.String() {
		t.Fatalf("reactivate success audit = %v, want one carrying ada's id", ok)
	}
	if bytes.Contains(env.logs.Bytes(), []byte("supersecret")) {
		t.Fatal("the password must never reach the logs")
	}
}

func TestReactivateCredentialFailuresAreLoginsAnswer(t *testing.T) {
	env, _ := reactivateEnv(t)
	selfDeactivate(t, env)
	for name, body := range map[string]string{
		"wrong password":  adaWrongCreds,
		"unknown account": `{"identifier":"nobody@example.test","password":"supersecret"}`,
	} {
		got := postTo(env.srv, "/api/v1/auth/reactivate", body)
		want := postTo(env.srv, "/api/v1/auth/login", body)
		assertSameAnswer(t, name, got, want)
		if got.Code != http.StatusUnauthorized {
			t.Fatalf("%s = %d, want 401", name, got.Code)
		}
	}
	fail := findAudit(auditEvents(t, env.logs), observability.ActionAccountReactivate, observability.ResultFailure)
	if fail == nil || fail["reason"] != "invalid_credentials" {
		t.Fatalf("credential failure audit = %v, want reason invalid_credentials", fail)
	}
	if _, has := fail["actor_id"]; has {
		t.Fatal("a failure before the password is proven must not name an account")
	}
	if env.authRepo.users["ada@example.test"].IsActive {
		t.Fatal("a failed credential must not reactivate")
	}
}

func TestReactivateRefusesAccountsItsOwnerCannotReopen(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(t *testing.T, env *accountEnv, owner string, id uuid.UUID)
		reason string
	}{
		{"inactive without a marker (imported or closed before 0198)", func(_ *testing.T, env *accountEnv, _ string, id uuid.UUID) {
			delete(env.authRepo.selfDeactivated, id)
		}, auth.ReactivationRefusedNoMarker},
		{"marker plus ban row", func(_ *testing.T, env *accountEnv, _ string, id uuid.UUID) {
			env.authRepo.bans = map[uuid.UUID]sqlcgen.UserBan{id: {UserID: id}}
		}, auth.ReactivationRefusedBanned},
		{"staff disable after self-deactivate", func(t *testing.T, env *accountEnv, owner string, id uuid.UUID) {
			if rec := patchUser(env, owner, id.String(), `{"is_active":false,"ban_reason":"spam"}`); rec.Code != http.StatusOK {
				t.Fatalf("admin disable = %d; body=%s", rec.Code, rec.Body.String())
			}
		}, auth.ReactivationRefusedBanned},
		{"tombstoned", func(_ *testing.T, env *accountEnv, _ string, _ uuid.UUID) {
			u := env.authRepo.users["ada@example.test"]
			u.DeletedAt = pgtype.Timestamptz{Time: time.Now(), Valid: true}
			env.authRepo.users["ada@example.test"] = u
		}, auth.ReactivationRefusedDeleted},
		{"confirmed second factor", func(_ *testing.T, env *accountEnv, _ string, id uuid.UUID) {
			env.authRepo.mfaOf = func(u uuid.UUID) bool { return u == id }
		}, auth.ReactivationRefusedMFA},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, owner := reactivateEnv(t)
			_, id := selfDeactivate(t, env)
			tc.setup(t, env, owner, id)

			got := postTo(env.srv, "/api/v1/auth/reactivate", adaCreds)
			login := postTo(env.srv, "/api/v1/auth/login", adaCreds)
			if c, m := errorEnvelope(t, got); got.Code != http.StatusForbidden || c != "forbidden" || m != "account is disabled" {
				t.Fatalf("refusal = %d %s %q, want the generic 403", got.Code, c, m)
			}
			// Login says "banned" to whoever proves the password, so they can appeal.
			// Every other answer is the generic one, byte for byte bar the request id.
			if tc.reason == auth.ReactivationRefusedBanned {
				if c, _ := errorEnvelope(t, login); login.Code != http.StatusForbidden || c != "account_banned" {
					t.Fatalf("login = %d %s, want 403 account_banned", login.Code, c)
				}
			} else {
				assertSameAnswer(t, "login", login, got)
			}
			if env.authRepo.users["ada@example.test"].IsActive {
				t.Fatal("a refused reactivation must leave the account inactive")
			}
			fail := findAudit(auditEvents(t, env.logs), observability.ActionAccountReactivate, observability.ResultFailure)
			if fail == nil || fail["reason"] != tc.reason || fail["actor_id"] != id.String() {
				t.Fatalf("refusal audit = %v, want reason %q for %s", fail, tc.reason, id)
			}
			// Still refused after a retry: nothing about the attempt opened it.
			if again := postTo(env.srv, "/api/v1/auth/reactivate", adaCreds); again.Code != http.StatusForbidden {
				t.Fatalf("retry = %d, want 403", again.Code)
			}
		})
	}
}

func TestReactivateValidatesItsBody(t *testing.T) {
	env, _ := reactivateEnv(t)
	for _, body := range []string{`{}`, `{"identifier":"ada@example.test"}`, `{"email":"a@example.test","identifier":"ada","password":"x"}`} {
		if rec := postTo(env.srv, "/api/v1/auth/reactivate", body); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s = %d, want 422", body, rec.Code)
		}
	}
}

// TestReactivateSharesTheStrictAuthLimiter: /reactivate and /login draw from
// ONE per-IP bucket. Each mix below stays within a per-route budget of 2, so it
// is throttled only if the two routes share the bucket.
func TestReactivateSharesTheStrictAuthLimiter(t *testing.T) {
	login := `{"email":"ada@example.test","password":"wrong"}`
	for name, seq := range map[string][]string{
		"login, reactivate, then reactivate": {"/api/v1/auth/login", "/api/v1/auth/reactivate", "/api/v1/auth/reactivate"},
		"reactivate, login, then login":      {"/api/v1/auth/reactivate", "/api/v1/auth/login", "/api/v1/auth/login"},
	} {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			srv := newAuthLimitedServer(t, &buf, 2, &fakeCounter{})
			for i, path := range seq {
				body := adaWrongCreds
				if path == "/api/v1/auth/login" {
					body = login
				}
				rec := postTo(srv, path, body)
				last := i == len(seq)-1
				if last && rec.Code != http.StatusTooManyRequests {
					t.Fatalf("call #%d (%s) = %d, want 429: the routes must share one bucket", i+1, path, rec.Code)
				}
				if !last && rec.Code == http.StatusTooManyRequests {
					t.Fatalf("call #%d (%s) throttled too early", i+1, path)
				}
			}
		})
	}
}

// TestReactivateQueuesTheIPFSReevaluation: the same best-effort follow-up the
// admin re-enable queues, once per actual reactivation, and its failure does
// not fail the request.
func TestReactivateQueuesTheIPFSReevaluation(t *testing.T) {
	mirror := &fakeIPFSMirror{reevalErr: errors.New("queue write failed")}
	env, _ := reactivateEnv(t, WithIPFSMirrorService(mirror))
	selfDeactivate(t, env)
	if rec := postTo(env.srv, "/api/v1/auth/reactivate", adaCreds); rec.Code != http.StatusNoContent {
		t.Fatalf("reactivate with a failing mirror queue = %d, want 204", rec.Code)
	}
	if rec := postTo(env.srv, "/api/v1/auth/reactivate", adaCreds); rec.Code != http.StatusNoContent {
		t.Fatalf("second reactivate = %d", rec.Code)
	}
	if mirror.reevalHits != 2 {
		t.Fatalf("re-evaluations queued = %d, want 2: one for closing, one for reopening, none for the no-op", mirror.reevalHits)
	}
}

// TestReactivateDoubleSubmitAnswersSuccess: the losing request of a double
// submit (the other one reactivated the account first) gets the same 204 and is
// audited as already_active, not as a refusal.
func TestReactivateDoubleSubmitAnswersSuccess(t *testing.T) {
	env, _ := reactivateEnv(t)
	_, id := selfDeactivate(t, env)
	env.authRepo.lostReactivationRace = true
	if rec := postTo(env.srv, "/api/v1/auth/reactivate", adaCreds); rec.Code != http.StatusNoContent {
		t.Fatalf("losing a double submit = %d; body=%s, want 204", rec.Code, rec.Body.String())
	}
	events := auditEvents(t, env.logs)
	ok := findAudit(events, observability.ActionAccountReactivate, observability.ResultSuccess)
	if ok == nil || ok["reason"] != "already_active" || ok["actor_id"] != id.String() {
		t.Fatalf("audit = %v, want a success with reason already_active", ok)
	}
	if findAudit(events, observability.ActionAccountReactivate, observability.ResultFailure) != nil {
		t.Fatal("the losing request must not be audited as a refusal")
	}
}
