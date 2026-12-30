package httpapi

// ATProto identity-login endpoints (see internal/auth ATProtoOAuthService and
// internal/atproto for the protocol client).
//
// Browser flow:
//
//	POST /api/v1/auth/atproto/start     → resolves+verifies the handle, runs
//	    PAR, seals the per-attempt state (incl. the ephemeral DPoP key) into a
//	    short-lived, HMAC-signed, httpOnly vidra_atproto_state cookie, and
//	    returns {authorization_url}. The SPA fetches this with credentials, then
//	    top-level-navigates to the URL.
//	GET  /api/v1/auth/atproto/callback  → verifies the signed attempt cookie
//	    against the returned state, enforces the iss/sub/scope invariants, mints
//	    the normal Vidra session in COOKIE MODE, and 302-redirects to the
//	    validated return_to with ?oauth=1 (the SPA then calls POST /auth/refresh
//	    with credentials to obtain its access token).
//	GET  /api/v1/auth/atproto/client-metadata.json → the public OAuth client
//	    metadata document (production hosted-client mode).
//
// Redirect validation: the OAuth redirect_uri and client_id are always derived
// server-side from PUBLIC_BASE_URL (never from request parameters); the
// post-login return_to is accepted only as a same-origin relative path and
// travels inside the signed state cookie.

import (
	"crypto/subtle"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"

	"github.com/vidra/vidra-core/internal/auth"
	"github.com/vidra/vidra-core/internal/observability"
)

// atprotoStateCookieName carries the signed per-attempt login state between the
// start request and the auth-server callback.
const atprotoStateCookieName = "vidra_atproto_state"

// atprotoStateCookiePath scopes the state cookie to the ATProto login routes.
const atprotoStateCookiePath = "/api/v1/auth/atproto"

// atprotoStateTTL bounds one login attempt (client-side Max-Age + server-side
// age check).
const atprotoStateTTL = 10 * time.Minute

// atprotoStatePayload is the signed content of the state cookie: the whole
// ATProtoState plus an issued-at.
//
// Note the DPoP PRIVATE key JWK rides inside this signed, httpOnly cookie. That
// is safe: it is flow-ephemeral (a fresh key per attempt), useless after the
// single-use 10-minute exchange, and its only holder is the resource owner's own
// browser. Signing (HMAC over the JWT secret) prevents tampering; HttpOnly keeps
// it out of scripts.
type atprotoStatePayload struct {
	auth.ATProtoState
	IssuedAt int64 `json:"iat"`
	// Purpose is "" for a login and "step_up" for a re-authentication started
	// from an existing session (auth_step_up.go). The empty value is the login,
	// so every cookie sealed before step-up existed keeps its meaning.
	Purpose string `json:"purpose,omitempty"`
	// UserID and SessionID bind a step_up attempt to the browser that started
	// it. They are inside the SIGNED payload, so a caller cannot re-point
	// somebody else's completed round trip at their own account.
	UserID    string `json:"uid,omitempty"`
	SessionID string `json:"sid,omitempty"`
}

func (p atprotoStatePayload) stateToken() string { return p.State }
func (p atprotoStatePayload) issuedAt() int64    { return p.IssuedAt }

// sealATProtoState encodes and HMAC-signs the payload (key: the JWT secret — the
// same trust domain as the sessions the flow mints). See statecookie.go.
func (s *Server) sealATProtoState(p atprotoStatePayload) (string, error) {
	return sealState(s.cfg.JWTSecret, p)
}

// openATProtoState verifies and decodes a sealed state cookie value, rejecting
// bad signatures, malformed payloads, and expired attempts.
func (s *Server) openATProtoState(sealed string) (atprotoStatePayload, bool) {
	return openState[atprotoStatePayload](s.cfg.JWTSecret, sealed, atprotoStateTTL)
}

// setATProtoStateCookie parks the sealed attempt for the round trip to the auth
// server. Lax: it must still ride the top-level GET back from it.
func (s *Server) setATProtoStateCookie(c *echo.Context, sealed string) {
	s.writeStateCookie(c, atprotoStateCookieName, atprotoStateCookiePath, sealed, atprotoStateTTL)
}

func (s *Server) clearATProtoStateCookie(c *echo.Context) {
	s.clearStateCookie(c, atprotoStateCookieName, atprotoStateCookiePath)
}

// atprotoLoginStartRequest is the POST /auth/atproto/start body.
type atprotoLoginStartRequest struct {
	// Handle is the ATProto handle to sign in with (e.g. alice.bsky.social).
	Handle string `json:"handle"`
	// ReturnTo is where to send the browser after the flow (same-origin path).
	ReturnTo string `json:"return_to"`
	// TermsAccepted is the signup form's tick; it matters only if this handle
	// turns out to be a first sign-in (see oauthStatePayload.TermsAccepted).
	TermsAccepted bool `json:"terms_accepted,omitempty"`
	// AgeAttestation is the signup form's minimum-age tick, consulted the same way.
	AgeAttestation bool `json:"age_attestation,omitempty"`
}

func (r atprotoLoginStartRequest) Validate() []FieldError {
	var fes []FieldError
	h := strings.TrimSpace(r.Handle)
	if h == "" {
		fes = append(fes, FieldError{Field: "handle", Message: "is required"})
	} else if !strings.Contains(h, ".") || strings.ContainsAny(h, " \t") {
		fes = append(fes, FieldError{Field: "handle", Message: "must be a domain-style handle (e.g. alice.bsky.social)"})
	}
	return fes
}

// atprotoLoginStartResponse carries the auth-server authorization URL.
type atprotoLoginStartResponse struct {
	AuthorizationURL string `json:"authorization_url"`
}

// handleATProtoLoginStart begins the identity-login flow: it seals the attempt
// state into the signed cookie and returns the authorization URL for a top-level
// navigation. 503 when disabled, 422 for a bad handle/return_to, 502 for
// resolution/upstream failures.
func (s *Server) handleATProtoLoginStart(c *echo.Context) error {
	var in atprotoLoginStartRequest
	if err := bindAndValidate(c, &in); err != nil {
		return err
	}
	returnTo, ok := safeReturnPath(in.ReturnTo)
	if !ok {
		return &ValidationError{Fields: []FieldError{
			{Field: "return_to", Message: "must be a same-origin relative path"},
		}}
	}
	authURL, st, err := s.atprotologinsvc.Begin(c.Request().Context(), in.Handle, returnTo)
	if err != nil {
		return atprotoLoginError(err)
	}
	st.TermsAccepted = in.TermsAccepted
	st.AgeAttested = in.AgeAttestation
	sealed, err := s.sealATProtoState(atprotoStatePayload{ATProtoState: st, IssuedAt: time.Now().Unix()})
	if err != nil {
		return err
	}
	s.setATProtoStateCookie(c, sealed)
	return c.JSON(http.StatusOK, atprotoLoginStartResponse{AuthorizationURL: authURL})
}

// handleATProtoLoginCallback finishes the flow: it verifies the signed attempt
// cookie against the returned state, then turns the verified identity into a
// cookie-mode Vidra session before redirecting to return_to?oauth=1. Protocol
// violations (missing/forged/expired state, missing code) are 400; user-actionable
// outcomes (denied, identity mismatch, upstream, conflict, disabled account)
// redirect with ?oauth_error=<code>.
func (s *Server) handleATProtoLoginCallback(c *echo.Context) error {
	ck, err := c.Cookie(atprotoStateCookieName)
	if err != nil || ck == nil || ck.Value == "" {
		s.audit(c, observability.ActionLogin, observability.ResultFailure, "", "atproto_state_missing")
		return echo.NewHTTPError(http.StatusBadRequest, "missing or expired atproto login state")
	}
	// Single-use: the attempt cookie never survives its callback.
	s.clearATProtoStateCookie(c)
	p, ok := s.openATProtoState(ck.Value)
	if !ok {
		s.audit(c, observability.ActionLogin, observability.ResultFailure, "", "atproto_state_invalid")
		return echo.NewHTTPError(http.StatusBadRequest, "missing or expired atproto login state")
	}
	returnTo, ok := safeReturnPath(p.ReturnTo)
	if !ok {
		returnTo = "/"
	}
	if errCode := c.QueryParam("error"); errCode != "" {
		// The user denied consent (or the auth server refused). Not a protocol
		// violation — hand the browser back with a stable code.
		s.audit(c, observability.ActionLogin, observability.ResultFailure, "", "atproto_provider_denied")
		return oauthErrorRedirect(c, returnTo, "access_denied")
	}
	if subtle.ConstantTimeCompare([]byte(c.QueryParam("state")), []byte(p.State)) != 1 {
		s.audit(c, observability.ActionLogin, observability.ResultFailure, "", "atproto_state_mismatch")
		return echo.NewHTTPError(http.StatusBadRequest, "atproto state mismatch")
	}
	code := c.QueryParam("code")
	if code == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "missing authorization code")
	}

	// A step-up attempt runs the SAME verification and then stops short of a
	// session: it mints an assertion for the account that is already signed in
	// (auth_step_up.go). Branching here — after the state, error and code
	// checks — is what keeps the two flows sharing every protocol invariant.
	if p.Purpose == stepUpPurpose {
		did, err := s.atprotologinsvc.VerifyAssertion(c.Request().Context(), p.ATProtoState, code, c.QueryParam("iss"))
		if err != nil {
			s.audit(c, observability.ActionStepUpGrant, observability.ResultFailure, p.UserID, atprotoStepUpReason(err))
			return stepUpErrorRedirect(c, returnTo, atprotoStepUpCode(err))
		}
		uid, uerr := uuid.Parse(p.UserID)
		linked := uerr == nil && s.atprotologinsvc.SubjectLinkedTo(c.Request().Context(), did, uid)
		return s.completeStepUp(c, returnTo, auth.ATProtoProviderName, p.UserID, p.SessionID, linked)
	}

	// ONE verification, then the decision — the OIDC twin's structure, for the
	// same reason: the authorization code is single-use, so the callback cannot
	// verify a second time after learning what the attempt was for.
	did, err := s.atprotologinsvc.VerifyAssertion(c.Request().Context(), p.ATProtoState, code, c.QueryParam("iss"))
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrATProtoDisabled):
			return atprotoLoginError(err)
		case errors.Is(err, auth.ErrATProtoIdentityMismatch):
			s.audit(c, observability.ActionLogin, observability.ResultFailure, "", "atproto_identity_mismatch")
			if p.Purpose == oauthLinkPurpose {
				return oauthLinkRedirect(c, returnTo, "link_error", "atproto_identity_mismatch")
			}
			return oauthErrorRedirect(c, returnTo, "atproto_identity_mismatch")
		case errors.Is(err, auth.ErrATProtoUpstream):
			s.audit(c, observability.ActionLogin, observability.ResultFailure, "", "atproto_upstream")
			if p.Purpose == oauthLinkPurpose {
				return oauthLinkRedirect(c, returnTo, "link_error", "atproto_upstream")
			}
			return oauthErrorRedirect(c, returnTo, "atproto_upstream")
		}
		return err
	}

	// The link branch: attach this DID to the account that STARTED the attempt.
	if p.Purpose == oauthLinkPurpose {
		uid, uerr := uuid.Parse(p.UserID)
		if uerr != nil {
			s.audit(c, observability.ActionOAuthLink, observability.ResultFailure, "", "unbound_state")
			return oauthLinkRedirect(c, returnTo, "link_error", "link_failed")
		}
		outcome, lerr := s.atprotologinsvc.LinkIdentity(c.Request().Context(), uid, p.ATProtoState, did)
		return s.finishATProtoLink(c, returnTo, uid, outcome, lerr, "link_error")
	}

	// A login-purpose callback inside a live session links rather than switches
	// — the OIDC twin's ruling, applied here so the bypass cannot simply move.
	// The failure key is the login page's, because that is where this lands.
	if uid, ok := s.linkedAccountForCallback(c); ok {
		outcome, lerr := s.atprotologinsvc.LinkIdentity(c.Request().Context(), uid, p.ATProtoState, did)
		return s.finishATProtoLink(c, returnTo, uid, outcome, lerr, "oauth_error")
	}

	deviceTok := s.withDevice(c)
	sess, err := s.atprotologinsvc.ResolveVerified(c.Request().Context(), p.ATProtoState, did, c.Request().UserAgent())
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrTermsRequired):
			s.audit(c, observability.ActionLogin, observability.ResultFailure, "", "terms_required")
			return oauthErrorRedirect(c, returnTo, "terms_required")
		case errors.Is(err, auth.ErrAgeRequired):
			s.audit(c, observability.ActionLogin, observability.ResultFailure, "", "age_required")
			return oauthErrorRedirect(c, returnTo, "age_required")
		case errors.Is(err, auth.ErrAccountDisabled):
			s.audit(c, observability.ActionLogin, observability.ResultFailure, "", "account_disabled")
			return oauthErrorRedirect(c, returnTo, "account_disabled")
		case errors.Is(err, auth.ErrOwnerClaimRequired):
			s.audit(c, observability.ActionLogin, observability.ResultFailure, "", "owner_claim_required")
			return oauthErrorRedirect(c, returnTo, "owner_claim_required")
		// The instance's registration policy, for a first sign-in only: an
		// already-linked identity never reaches these (it logged in above), so
		// closing signups does not sign anyone out.
		case errors.Is(err, auth.ErrRegistrationClosed):
			s.audit(c, observability.ActionLogin, observability.ResultFailure, "", "registration_closed")
			return oauthErrorRedirect(c, returnTo, "registration_closed")
		case errors.Is(err, auth.ErrRegistrationPending):
			s.audit(c, observability.ActionRegistrationRequest, observability.ResultSuccess, "", "pending_approval")
			return oauthErrorRedirect(c, returnTo, "registration_pending")
		case errors.Is(err, auth.ErrConflict), errors.Is(err, auth.ErrHandleReserved):
			s.audit(c, observability.ActionLogin, observability.ResultFailure, "", "atproto_conflict")
			return oauthErrorRedirect(c, returnTo, "conflict")
		}
		return err
	}

	// The second factor applies to a Bluesky sign-in too. A30 recorded the gate
	// living in the password path alone; refusing it here and not for OIDC would
	// only move the bypass one provider over.
	if sess.MFARequired {
		s.audit(c, observability.ActionLogin, observability.ResultFailure, sess.User.ID.String(), "mfa_required")
		s.setMFAPendingCookie(c, sess.MFAToken)
		return mfaChallengeRedirect(c, returnTo)
	}

	// Audit the concrete outcome; every path is also a login. The reason names the
	// provider, never a DID, token, or handle.
	if sess.Outcome == auth.OAuthCreated {
		s.audit(c, observability.ActionRegister, observability.ResultSuccess, sess.User.ID.String(), "atproto")
	}
	s.audit(c, observability.ActionLogin, observability.ResultSuccess, sess.User.ID.String(), "atproto")

	// A top-level navigation cannot safely receive a bearer token, so the session
	// is cookie-mode: the rotating refresh token travels in the httpOnly
	// vidra_refresh cookie and the SPA obtains its access token via
	// POST /auth/refresh (credentials included).
	s.setRefreshCookie(c, sess.Tokens.RefreshToken)
	s.setDeviceCookie(c, deviceTok)
	return atprotoLoginSuccessRedirect(c, returnTo)
}

// finishATProtoLink renders the outcome of an ATProto link attempt with the
// same codes the OIDC twin uses, so a client renders one vocabulary.
func (s *Server) finishATProtoLink(c *echo.Context, returnTo string, userID uuid.UUID, outcome auth.OAuthOutcome, err error, errorKey string) error {
	if err != nil {
		code := "link_failed"
		switch {
		case errors.Is(err, auth.ErrOAuthIdentityClaimed):
			code = "identity_belongs_to_another_account"
		case errors.Is(err, auth.ErrOAuthProviderAlreadyLinked):
			code = "provider_already_linked"
		case errors.Is(err, auth.ErrAccountDisabled):
			code = "account_disabled"
		case errors.Is(err, auth.ErrATProtoDisabled):
			code = "atproto_disabled"
		}
		s.audit(c, observability.ActionOAuthLink, observability.ResultFailure, userID.String(), code)
		return oauthLinkRedirect(c, returnTo, errorKey, code)
	}
	if outcome == auth.OAuthLinked {
		s.audit(c, observability.ActionOAuthLink, observability.ResultSuccess, userID.String(), "oauth:"+auth.ATProtoProviderName)
	}
	return oauthLinkRedirect(c, returnTo, "link", auth.ATProtoProviderName)
}

// handleATProtoClientMetadata serves the public OAuth client-metadata document
// (production hosted-client mode). No auth; always mounted.
//
// The document is no longer a boot constant: client_name tracks the white-label
// setting (branding_hide_software_name), so it must say how long a cache may hold
// it rather than leave every proxy and PDS to guess. 60s is short enough that an
// admin's flip shows up promptly and long enough that a PDS re-fetching during a
// login burst does not hit the API once per authorization.
func (s *Server) handleATProtoClientMetadata(c *echo.Context) error {
	c.Response().Header().Set("Cache-Control", "public, max-age=60")
	return c.JSON(http.StatusOK, s.atprotologinsvc.ClientMetadata())
}

// atprotoLoginSuccessRedirect sends the browser back to the (already validated)
// return_to path with ?oauth=1 so the SPA knows to fetch its access token,
// preserving any query the path already carried.
func atprotoLoginSuccessRedirect(c *echo.Context, returnTo string) error {
	u, err := url.Parse(returnTo)
	if err != nil {
		u = &url.URL{Path: "/"}
	}
	q := u.Query()
	q.Set("oauth", "1")
	u.RawQuery = q.Encode()
	return c.Redirect(http.StatusFound, u.String())
}

// atprotoLoginError maps ATProto login-service sentinels to HTTP error envelopes
// with stable machine codes. It never surfaces a PDS/auth-server URL, token, or
// upstream body.
func atprotoLoginError(err error) error {
	switch {
	case errors.Is(err, auth.ErrATProtoDisabled):
		return &ATProtoLoginError{Status: http.StatusServiceUnavailable, Code: "atproto_disabled", Message: "ATProto login is not enabled on this instance"}
	case errors.Is(err, auth.ErrATProtoInvalidHandle):
		return &ATProtoLoginError{Status: http.StatusUnprocessableEntity, Code: "invalid_handle", Message: "that is not a valid ATProto handle"}
	case errors.Is(err, auth.ErrATProtoResolution):
		return &ATProtoLoginError{Status: http.StatusBadGateway, Code: "atproto_resolution_failed", Message: "could not resolve that ATProto identity"}
	case errors.Is(err, auth.ErrATProtoUpstream):
		return &ATProtoLoginError{Status: http.StatusBadGateway, Code: "atproto_upstream", Message: "could not reach the ATProto server; please try again"}
	default:
		return err
	}
}

// atprotoStepUpCode maps a verification failure on the STEP-UP branch to the
// stable ?step_up_error= code the settings page renders. A step-up never
// redirects with an oauth_error: it is not a sign-in, and the page that
// receives it is not the login page.
func atprotoStepUpCode(err error) string {
	switch {
	case errors.Is(err, auth.ErrATProtoDisabled):
		return "atproto_disabled"
	case errors.Is(err, auth.ErrATProtoIdentityMismatch):
		return "step_up_identity_mismatch"
	case errors.Is(err, auth.ErrATProtoUpstream), errors.Is(err, auth.ErrATProtoResolution):
		return "atproto_upstream"
	}
	return "step_up_failed"
}

// atprotoStepUpReason is the audit reason for the same failure. It names the
// rule and never a DID, handle, token or upstream URL.
func atprotoStepUpReason(err error) string { return atprotoStepUpCode(err) }
