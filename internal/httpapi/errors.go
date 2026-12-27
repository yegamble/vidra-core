package httpapi

import (
	"context"
	"errors"
	"github.com/vidra/vidra-core/internal/auth"
	"net/http"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/vidra/vidra-core/internal/ipfscontrol"
	"github.com/vidra/vidra-core/internal/jobstatus"
	"github.com/vidra/vidra-core/internal/pgconv"
	"github.com/vidra/vidra-core/internal/storage"
	"github.com/vidra/vidra-core/internal/video"
)

// ErrorResponse is the single, consistent JSON error envelope returned by every
// endpoint. The frontend and any API consumer can rely on this shape for all
// non-2xx responses. It is documented in api/openapi.yaml as ErrorResponse.
type ErrorResponse struct {
	Error ErrorBody `json:"error"`
}

// ErrorBody carries the machine-readable code, a human-readable message, and the
// request ID so a user can quote it when reporting a problem.
type ErrorBody struct {
	// Code is a stable, snake_case identifier for the error class.
	Code string `json:"code"`
	// Message is a human-readable description. It never leaks internal detail
	// for 5xx errors.
	Message string `json:"message"`
	// RequestID correlates the response with server logs. Omitted when unknown.
	RequestID string `json:"request_id,omitempty"`
	// Fields lists field-level validation problems. Present only on validation
	// failures (422 unprocessable_entity).
	Fields []FieldError `json:"fields,omitempty"`
	// VideoID and ShortCode name the video a password_required 401 refers to,
	// and are present ONLY on that code.
	//
	// They are not a leak. A password_required response already admits the
	// video exists — that is its documented purpose, the deliberate exception to
	// the 404-for-invisible rule so a watch page can render an unlock prompt —
	// and the caller reached it by presenting one of these identifiers already.
	// Neither is a credential: every read path re-runs passwordGate keyed on the
	// id, so holding it opens nothing without the password or a playback token.
	// The one surface the id does reach, POST /videos/{id}/unlock, is ALWAYS
	// rate-limited (it shares the login limiter; see server.go), so this widens
	// no password-guessing surface — it hands the caller a second name for a
	// video it already named.
	//
	// They are here because a caller who arrived by SHORT CODE cannot otherwise
	// reach POST /videos/{id}/unlock, which is keyed on the uuid. Without this
	// the unlock prompt on a /v/{code} page has nowhere to post.
	VideoID   string `json:"video_id,omitempty"`
	ShortCode string `json:"short_code,omitempty"`
	// SuspendedUntil and SuspensionReason are present ONLY on account_suspended,
	// which login answers after the password is proven: when the suspension ends
	// and the reason staff gave the account holder.
	SuspendedUntil   *time.Time `json:"suspended_until,omitempty"`
	SuspensionReason string     `json:"suspension_reason,omitempty"`
	// BanReason is present ONLY on account_banned, under the same rule.
	BanReason string `json:"ban_reason,omitempty"`
	// AppealToken is present on both when the holder may appeal from here: it
	// opens POST /auth/appeals for that one action and is no session.
	AppealToken string `json:"appeal_token,omitempty"`
	// StepUpProviders names the sign-in providers that can satisfy a
	// `step_up_required` 403, and is present ONLY on that code. It is the
	// caller's OWN linked identities — the same list GET /me/oauth-identities
	// already returns to them — so it discloses nothing new, and without it the
	// client would have to guess which button to offer on a refusal whose whole
	// purpose is to name the remedy.
	StepUpProviders []string `json:"step_up_providers,omitempty"`
	// Reason classifies a `mail_test_failed` 502, and is present ONLY on that
	// code. It is internal/mail's Reason vocabulary — auth_failed,
	// sender_rejected, rate_limited, provider_unavailable, timeout,
	// connect_failed, tls_failed, rejected, secret_undecryptable — which is the
	// safe half of a delivery failure: the classification, never the relay's or
	// the vendor's own words (those routinely quote the recipient address back
	// and go to the server log alone).
	//
	// Without it the admin panel could only ever say "the relay refused it",
	// and the single most common self-hosting failure — a host that blocks
	// outbound 25/465/587, which is every DigitalOcean droplet — is
	// indistinguishable from a wrong password.
	Reason string `json:"reason,omitempty"`
	// Port is the SMTP port that failed, present only alongside Reason on a
	// mail_test_failed 502 for the SMTP transport. It is what turns
	// connect_failed into the sentence that actually helps: "your host blocks
	// this port; try 2525 or an API provider". It is the port the operator
	// themselves configured — no disclosure.
	Port int `json:"port,omitempty"`
}

// httpErrorHandler is Echo's central error handler. It converts any error
// (including *echo.HTTPError raised by handlers and middleware) into the
// consistent ErrorResponse envelope, logs 5xx errors, and never exposes raw
// internal error text to clients on a 500.
func (s *Server) httpErrorHandler(c *echo.Context, err error) {
	if resp, _ := echo.UnwrapResponse(c.Response()); resp != nil && resp.Committed {
		return
	}

	status := http.StatusInternalServerError
	message := "an unexpected error occurred"
	// code, when set here, is a known-safe override that survives the 5xx
	// message-scrubbing below (e.g. a request timeout).
	code := ""
	// fields carries field-level validation errors when present.
	var fields []FieldError

	var he *echo.HTTPError
	// Echo v5's sentinel errors (ErrNotFound from the router, the body limit's
	// 413, …) are not *echo.HTTPError; they only carry a status code.
	var sc echo.HTTPStatusCoder
	var ve *ValidationError
	var qe *QuotaExceededError
	var dqe *DailyQuotaExceededError
	var evr *EmailVerificationRequiredError
	var ads *AccountDeactivatedSelfError
	var sus *auth.SuspendedError
	var ban *auth.BannedError
	var ocr *OwnerClaimRequiredError
	var oci *OwnerClaimInvalidError
	var fd *FeatureDisabledError
	var id *IPFSDisabledError
	var lnc *LiveNotConfiguredError
	var pinc *PlatformImportNotConfiguredError
	var csnc *ChannelSyncNotConfiguredError
	var acnc *AutoCaptionsNotConfiguredError
	var snc *ScannerNotConfiguredError
	var ssr *SafetyScanRejectedError
	var fml *ForeignMediaLayoutError
	var videoID, shortCode string
	var stepUpProviders []string
	var suspendedUntil *time.Time
	var suspensionReason, banReason, appealToken string
	// mailReason/mailPort are the safe, machine-readable half of a mail_test_failed
	// 502 (see ErrorBody.Reason).
	var mailReason string
	var mailPort int
	var pr *PasswordRequiredError
	var sir *SignInRequiredError
	var tma *TooManyActiveUploadsError
	var dbe *DownloadBusyError
	var ibe *ImageBusyError
	var iuf *ImageUploadInFlightError
	// expected marks backpressure the server chose to apply: answered, counted,
	// and not an error in the log.
	var expected bool
	var dua *DownloadUnavailableError
	var cfd *ContactFormDisabledError
	var rc *ReplaceConflictError
	var su *SearchUnavailableError
	var ssu *SessionStoreUnavailableError
	var stg *storage.Error
	var ale *ATProtoLoginError
	var acr *AdminCreateRolledBackError
	var oue *OAuthUpstreamError
	var mtf *MailTestFailedError
	var mskm *MailSecretsKeyMissingError
	var oskm *OIDCSecretsKeyMissingError
	var mnc *MailNotConfiguredError
	var hr *HandleReservedError
	var op *OwnerProtectedError
	var la *LastAdminError
	var oo *OwnerOnlyError
	var ot *OwnerTargetError
	var otc *OwnerTransferConflictError
	var omt *OwnerMustTransferError
	var sur *StepUpRequiredError
	var snl *StepUpNotLinkedError
	var pas *PasswordAlreadySetError
	var oic *OAuthIdentityClaimedError
	var opl *OAuthProviderLinkedError
	var onc *OAuthNotConfiguredError
	switch {
	case clientCancelled(c, err):
		// FIRST: whatever a handler wrapped around it (a storage.Error, a driver
		// error), the caller is gone and nothing we say reaches them. A player
		// that seeks or tears down aborts its in-flight playlist/segment reads;
		// those were logged and counted as 500 "context canceled", which is
		// noise that buries real server faults. See clientCancelled for the guard.
		status = statusClientClosedRequest
		message = "client closed request"
		code = "client_closed_request"
	case errors.As(err, &oic):
		status = http.StatusConflict
		message = "that provider account is already connected to a different account here — sign in as that one, or disconnect it there first"
		code = "identity_belongs_to_another_account"
	case errors.As(err, &opl):
		status = http.StatusUnprocessableEntity
		message = "that provider is already connected to this account — disconnect it before connecting a different one"
		code = "provider_already_linked"
	case errors.As(err, &onc):
		status = http.StatusServiceUnavailable
		message = "single sign-on is not configured on this instance"
		code = "oauth_not_configured"
	case errors.As(err, &sur):
		status = http.StatusForbidden
		message = "confirm it is you with the account you sign in with, then try again"
		code = "step_up_required"
		stepUpProviders = sur.Providers
	case errors.As(err, &snl):
		status = http.StatusUnprocessableEntity
		message = "that sign-in provider is not linked to this account, so signing in with it would prove nothing about this one"
		code = "step_up_provider_not_linked"
	case errors.As(err, &pas):
		status = http.StatusUnprocessableEntity
		message = "this account already has a password — change it with your current one instead of setting a new first password"
		code = "password_already_set"
	case errors.As(err, &oo):
		status = http.StatusForbidden
		message = "only the instance owner can transfer ownership of this instance"
		code = "owner_only"
	case errors.As(err, &ot):
		status = http.StatusUnprocessableEntity
		message = "ownership can only be transferred to another administrator whose account is active — pick a live admin other than yourself, or promote one first"
		code = "owner_target_invalid"
	case errors.As(err, &otc):
		status = http.StatusConflict
		message = "another ownership transfer completed first; re-read who owns this instance before trying again"
		code = "owner_transfer_conflict"
	case errors.As(err, &omt):
		status = http.StatusUnprocessableEntity
		message = "you are this instance's owner, and there is exactly one owner slot that only you can move; transfer ownership to another administrator first, then close your account"
		code = "owner_must_transfer"
	case errors.As(err, &hr):
		status = http.StatusConflict
		message = "that name is already in use on this instance — accounts and channels share one namespace here, so a username and a channel handle cannot be the same. Pick another name"
		code = "handle_reserved"
	case errors.As(err, &op):
		status = http.StatusUnprocessableEntity
		message = "this is the instance owner's account: another administrator cannot demote, deactivate or delete it"
		code = "owner_protected"
	case errors.As(err, &la):
		status = http.StatusUnprocessableEntity
		message = "this is the last active administrator on this instance; promote another admin first, or the instance would have nobody who can reach its own console"
		code = "last_admin"
	case errors.As(err, &mtf):
		status = http.StatusBadGateway
		message = "the mail relay refused the test message. Check the SMTP host, port and credentials, then the relay's own logs — the server log for this request has its exact answer"
		code = "mail_test_failed"
		mailReason, mailPort = mtf.Reason, mtf.Port
	case errors.As(err, &mskm):
		status = http.StatusConflict
		message = "this deployment has no key-encryption key, so a mail password or provider API key cannot be stored sealed — and vidra will not store one in the clear. Set MFA_KEY_KEK (or share FEDERATION_KEY_KEK) and restart the api, then save again. An SMTP relay that needs no password can be saved without one"
		code = "mail_secrets_key_missing"
	case errors.As(err, &oskm):
		status = http.StatusConflict
		message = "this deployment has no key-encryption key, so an OIDC client secret cannot be stored sealed — and vidra will not store one in the clear. Set MFA_KEY_KEK (or share FEDERATION_KEY_KEK) and restart the api, then save again"
		code = "oidc_secrets_key_missing"
	case errors.As(err, &mnc):
		status = http.StatusServiceUnavailable
		message = "this instance has no outbound mail path, so " + mnc.consequence() +
			". Configure a transport on the admin email page — an SMTP relay or an API provider, which is the option that works on a host that blocks outbound 25/465/587 — and it takes effect without a restart. " +
			"The deploy-time alternative is still MAIL_ENABLED=true with SMTP_HOST, SMTP_PORT and SMTP_FROM, which does need one"
		code = "mail_not_configured"
	case errors.As(err, &acr):
		status = acr.Status
		message = acr.Message
		code = "admin_create_rolled_back"
	case errors.As(err, &ale):
		status = ale.Status
		message = ale.Message
		code = ale.Code
	case errors.As(err, &oue):
		status = oue.Status
		message = oue.Message
		code = oue.Code
	case errors.As(err, &ssu):
		status = http.StatusServiceUnavailable
		message = "this server cannot reach its session store right now, so it cannot tell whether you are signed in. Your session is unaffected — retry shortly"
		code = "session_store_unavailable"
	case errors.As(err, &su):
		status = http.StatusServiceUnavailable
		message = "search is temporarily unavailable"
		code = "search_unavailable"
	case errors.As(err, &stg):
		// A classified storage failure (internal/storage.Error): the credential
		// cannot write, the destination is full, or the store cannot be reached.
		// A17's typed-503 idiom, applied to the one refusal A24 measured as a
		// bare 500 on the upload path — see storageUnavailableMessage for why
		// the class and not the provider's sentence reaches the client.
		status = http.StatusServiceUnavailable
		message = storageUnavailableMessage(stg.Class)
		code = "storage_unavailable"
	case errors.As(err, &rc):
		status = http.StatusConflict
		message = rc.Reason
		if message == "" {
			message = "the video's file cannot be replaced right now"
		}
		code = "replace_conflict"
	case errors.As(err, &cfd):
		status = http.StatusConflict
		message = "the contact form is not available on this instance"
		code = "contact_form_disabled"
	case errors.As(err, &ve):
		status = http.StatusUnprocessableEntity
		message = "validation failed"
		code = "unprocessable_entity"
		fields = ve.Fields
	case errors.As(err, &pr):
		status = http.StatusUnauthorized
		message = "this video is password protected"
		code = "password_required"
		videoID, shortCode = pr.VideoID, pr.ShortCode
	case errors.As(err, &sir):
		status = http.StatusUnauthorized
		message = "sign in to watch this video"
		code = "sign_in_required"
	case errors.As(err, &qe):
		status = http.StatusUnprocessableEntity
		message = "storing this file would exceed your storage quota"
		code = "quota_exceeded"
	case errors.As(err, &dqe):
		status = http.StatusUnprocessableEntity
		message = "storing this file would exceed your daily upload quota; try again later"
		code = "daily_quota_exceeded"
	case errors.As(err, &evr):
		status = http.StatusForbidden
		message = "verify your email address to sign in; check your inbox for the verification link"
		code = "email_verification_required"
	case errors.As(err, &ads):
		status = http.StatusForbidden
		message = "you deactivated this account; confirm your password to reactivate it"
		code = "account_deactivated_self"
	case errors.As(err, &sus):
		status = http.StatusForbidden
		message = "this account is suspended"
		code = "account_suspended"
		suspendedUntil, suspensionReason, appealToken = &sus.Until, sus.Reason, sus.AppealToken
	case errors.As(err, &ban):
		status = http.StatusForbidden
		message = "this account is banned"
		code = "account_banned"
		banReason, appealToken = ban.Reason, ban.AppealToken
	case errors.As(err, &ocr):
		status = http.StatusForbidden
		message = "this instance is awaiting its owner; sign-ups open once first-run setup is complete"
		code = "owner_claim_required"
	case errors.As(err, &oci):
		status = http.StatusForbidden
		message = "invalid or already-used setup token"
		code = "owner_claim_invalid"
	case errors.As(err, &fd):
		status = http.StatusForbidden
		message = "this feature is disabled on this instance"
		code = "feature_disabled"
	case errors.As(err, &dua):
		status = http.StatusServiceUnavailable
		message = "this download cannot be prepared on this instance right now"
		code = "download_unavailable"
	case errors.As(err, &dbe):
		status = http.StatusServiceUnavailable
		message = "too many downloads are being prepared right now; try again shortly"
		code = "download_busy"
	case errors.As(err, &ibe):
		status = http.StatusServiceUnavailable
		message = "the server is busy processing images; try again shortly"
		code = "image_busy"
		expected = true
	case errors.As(err, &iuf):
		status = http.StatusTooManyRequests
		message = "an image upload for this account is already being processed; try again in a moment"
		code = "image_upload_in_flight"
	case errors.As(err, &tma):
		status = http.StatusTooManyRequests
		message = "you have too many uploads in progress; finish or cancel one and try again"
		code = "too_many_active_uploads"
	case errors.Is(err, ipfscontrol.ErrConflict):
		status, code, message = http.StatusConflict, "ipfs_config_conflict", "IPFS configuration changed; reload before applying"
	case errors.Is(err, ipfscontrol.ErrExternal):
		status, code, message = http.StatusConflict, "ipfs_external_provider", "external nodes do not support managed lifecycle operations"
	case errors.Is(err, ipfscontrol.ErrManagerUnavailable):
		status, code, message = http.StatusServiceUnavailable, "ipfs_manager_unavailable", "the IPFS host manager is unavailable"
	case errors.As(err, &id):
		status = http.StatusServiceUnavailable
		message = "IPFS mirroring is not enabled on this instance"
		code = "ipfs_disabled"
	case errors.As(err, &lnc):
		status = http.StatusServiceUnavailable
		message = "live streaming is turned on but this instance has no RTMP ingest to publish to. Set LIVE_RTMP_URL (and LIVE_HLS_ROOT, so the segments the media server writes can be served) and restart the api"
		code = "live_not_configured"
	case errors.As(err, &pinc):
		status = http.StatusServiceUnavailable
		message = "platform-URL import is turned on but this instance has no yt-dlp import path. Set YTDLP_IMPORT_ENABLED=true (and make sure the yt-dlp binary is on the api's PATH), then restart the api"
		code = "ytdlp_import_not_configured"
	case errors.As(err, &csnc):
		status = http.StatusServiceUnavailable
		message = "channel auto-sync is turned on but this instance has no yt-dlp import path to sync THROUGH — the sync path is a yt-dlp import path. Set YTDLP_IMPORT_ENABLED=true as well as CHANNEL_SYNC_ENABLED, then restart the api"
		code = "channel_sync_not_configured"
	case errors.As(err, &acnc):
		status = http.StatusServiceUnavailable
		message = "auto-captioning is turned on but this instance has no transcription endpoint to send audio to. Set the Whisper endpoint (WHISPER_ENDPOINT) and restart the api"
		code = "auto_captions_not_configured"
	case errors.As(err, &snc):
		status = http.StatusServiceUnavailable
		message = "this instance has no malware scanner, so it accepts no uploads or imports. Point CLAMAV_ADDR at a ClamAV daemon and restart the api — or, to run without scanning, set MALWARE_SCAN_MODE=disabled to say so on purpose"
		code = "scanner_not_configured"
	case errors.As(err, &ssr):
		// 422, not 4xx-with-a-signature: the creator learns their file was
		// refused and nothing about WHAT was found. The verdict lives in the
		// audit row and the moderation queue.
		status = http.StatusUnprocessableEntity
		message = video.SafetyScanRejectedMessage
		code = video.SafetyScanRejectedCode
	case errors.As(err, &fml):
		status = http.StatusConflict
		message = "this instance references media stored under another system's key layout, so the object store may still belong to a live instance (a reference-mode import points at the source's own bucket). Adopting it would let media garbage collection delete that instance's files. Re-send with force=true only once the source instance is retired or its media has been copied across"
		code = "foreign_media_layout"
	case errors.As(err, &he):
		status = he.Code
		if he.Message != "" {
			message = he.Message
		}
		// 501 Not Implemented is a documented, client-safe response (e.g. a
		// donation network without a signing path). Give it a stable code so
		// its message survives the generic 5xx message-scrubbing below.
		if status == http.StatusNotImplemented {
			code = "not_implemented"
		}
	case errors.As(err, &sc) && sc.StatusCode() != 0:
		status = sc.StatusCode()
		message = http.StatusText(status)
	case errors.Is(err, context.DeadlineExceeded):
		status = http.StatusServiceUnavailable
		message = "the request timed out"
		code = "request_timeout"
	case pgconv.IsUnavailable(err):
		// LAST, and after every typed case above, deliberately. A driver error
		// that some service already turned into a domain answer must keep that
		// answer; this branch is only for the raw one nothing classified.
		//
		// A34 measured the asymmetry it removes. With PostgreSQL stopped, an
		// AUTHENTICATED request answered a typed 503 session_store_unavailable —
		// requireAuth knows the difference between a refused token and a store
		// that could not be asked — while an ANONYMOUS read of the same instance
		// answered a bare 500 internal_error, because no anonymous path
		// classified the driver's error at all. One outage, two sentences, and
		// the uninformative one is what an ordinary visitor gets.
		//
		// 503 is the honest code for both: the request is refused, the cause is
		// this server's dependency rather than the caller's request, and a client
		// may retry. The message names the cause without the driver's error,
		// which can carry a DSN and would be reaching an unauthenticated caller.
		status = http.StatusServiceUnavailable
		message = "this server cannot reach its database right now, so it cannot answer this request. Nothing is wrong with what you asked for — retry shortly"
		code = "database_unavailable"
	}

	reqID := c.Response().Header().Get(echo.HeaderXRequestID)

	// 5xx errors are operator-facing: log them with context and never leak a
	// handler-provided message to the client — unless we already chose a
	// known-safe code/message above.
	if status >= http.StatusInternalServerError && !expected {
		// REDACTED, through the same seam the worker uses (jobstatus.RedactDetail,
		// reused rather than reimplemented). A24 found this line writing the full
		// object key — `storage: s3: put "web-videos/<uuid>.mp4": Access Denied.`
		// — where the worker's job logger writes `[redacted-key]` for the very
		// same failure. Two loggers disagreeing about whether a key is loggable
		// means the stricter one is decoration: whatever ships logs off this box
		// gets the key from here instead. The redaction also strips URLs,
		// credential-shaped pairs and email addresses, so a DSN or a recipient in
		// a driver's error stops landing here too.
		s.logger.Error("request failed",
			"error", jobstatus.RedactDetail(err.Error()),
			"method", c.Request().Method,
			"path", c.Path(),
			"status", status,
			"request_id", reqID,
		)
		if code == "" {
			message = "an unexpected error occurred"
		}
	}

	if code == "" {
		code = codeForStatus(status)
	}

	resp := ErrorResponse{Error: ErrorBody{
		Code:      code,
		Message:   message,
		RequestID: reqID,
		Fields:    fields,
		VideoID:   videoID,
		ShortCode: shortCode,

		SuspendedUntil:   suspendedUntil,
		SuspensionReason: suspensionReason,
		BanReason:        banReason,
		AppealToken:      appealToken,

		Reason:          mailReason,
		Port:            mailPort,
		StepUpProviders: stepUpProviders,
	}}

	var writeErr error
	if c.Request().Method == http.MethodHead {
		writeErr = c.NoContent(status)
	} else {
		writeErr = c.JSON(status, resp)
	}
	if writeErr != nil {
		s.logger.Error("failed to write error response", "error", writeErr, "request_id", reqID)
	}
}

// statusClientClosedRequest is nginx's non-standard 499: the client went away
// before the response. It is a 4xx, so it is neither logged at error level nor
// counted in the 5xx class.
const statusClientClosedRequest = 499

// clientCancelled reports whether err is the fallout of the CLIENT hanging up.
// Both halves are required: the error chain carries context.Canceled AND the
// request's own context is cancelled with Canceled. A cancelled internal or
// upstream context (a worker shutting down, a dependency's own cancel) leaves
// the request context live, so that stays a server fault. A request-deadline
// expiry is DeadlineExceeded, never Canceled, and keeps its 503.
func clientCancelled(c *echo.Context, err error) bool {
	if !errors.Is(err, context.Canceled) {
		return false
	}
	// requestDeadline derives the handler's context and cancels it on return,
	// before this runs, so the derived context cannot tell a hung-up client from
	// a finished request. It stashes the context it derived FROM, which only the
	// connection (or the server's shutdown) cancels.
	ctx := c.Request().Context()
	if parent, ok := c.Get(clientContextKey).(context.Context); ok {
		ctx = parent
	}
	return errors.Is(ctx.Err(), context.Canceled)
}

// clientContextKey is the echo context key requestDeadline stores the
// pre-deadline request context under.
const clientContextKey = "vidra.client_ctx"

// DownloadBusyError renders as 503 with the stable code "download_busy": every
// slot for building a video+audio download on request is taken. Backpressure,
// not a failure — the handler sets Retry-After, and the client retries (or takes
// the video-only file, which needs no process).
type DownloadBusyError struct{}

func (e *DownloadBusyError) Error() string { return "download busy" }

// ImageBusyError renders as 503 with the stable code "image_busy": the shared
// image-decode budget stayed full for the whole bounded wait. Backpressure, not
// a failure — the handler sets Retry-After and counts it
// (vidra_image_normalize_refused_total), so it is not logged as an error: under
// load that would be two ERROR lines per turned-away upload.
type ImageBusyError struct{}

func (e *ImageBusyError) Error() string { return "image decode busy" }

// ImageUploadInFlightError renders as 429 with the stable code
// "image_upload_in_flight": this account already has an identity-image upload
// being processed. Distinct from rate_limited — nothing is exhausted, and the
// retry succeeds as soon as the first upload finishes.
type ImageUploadInFlightError struct{}

func (e *ImageUploadInFlightError) Error() string { return "image upload in flight" }

// DownloadUnavailableError renders as 503 with the stable code
// "download_unavailable": the video+audio file cannot be built because the
// serving storage can supply neither a local path nor a presigned URL (for
// example during a storage migration). Retrying later may work.
type DownloadUnavailableError struct{}

func (e *DownloadUnavailableError) Error() string { return "download unavailable" }

// QuotaExceededError renders as 422 with the stable code "quota_exceeded":
// storing the incoming file would push the caller past their effective storage
// quota (per-user override, else INSTANCE_DEFAULT_QUOTA_BYTES). Raised by the
// upload/import handlers; never raised when the effective quota is unlimited.
type QuotaExceededError struct{}

func (e *QuotaExceededError) Error() string { return "storage quota exceeded" }

// DailyQuotaExceededError renders as 422 with the stable code
// "daily_quota_exceeded": storing the incoming file would push the caller past
// the instance's rolling-24h daily upload quota
// (default_user_daily_quota_bytes, config-parity W7). Distinct from
// quota_exceeded so the studio can tell "free up space" apart from "try again
// later". Never raised while no daily quota is configured.
type DailyQuotaExceededError struct{}

func (e *DailyQuotaExceededError) Error() string { return "daily upload quota exceeded" }

// EmailVerificationRequiredError renders as 403 with the stable code
// "email_verification_required": the credentials are valid, but the account
// was created while the registration email-verification gate was active and
// its email is still unverified (config-parity W7) — the session is withheld
// until the verification link is followed.
type EmailVerificationRequiredError struct{}

func (e *EmailVerificationRequiredError) Error() string { return "email verification required" }

// AccountDeactivatedSelfError renders as 403 with the stable code
// "account_deactivated_self": the credentials are valid, and the account is
// one its owner deactivated and may switch back on with POST /auth/reactivate.
// Login returns it only AFTER the password is proven, and only when that
// reactivation would be allowed; every other inactive account keeps the
// generic 403 "account is disabled".
type AccountDeactivatedSelfError struct{}

func (e *AccountDeactivatedSelfError) Error() string { return "account deactivated by its owner" }

// OwnerClaimRequiredError renders as 403 with the stable code
// "owner_claim_required": the instance is awaiting its owner (empty users
// table + an unclaimed owner-claim token), so every normal signup path refuses
// until POST /setup/claim-owner redeems the boot-logged token for the admin
// account.
type OwnerClaimRequiredError struct{}

func (e *OwnerClaimRequiredError) Error() string { return "owner claim required" }

// OwnerClaimInvalidError renders as 403 with the stable code
// "owner_claim_invalid": the presented owner-claim token is wrong, already
// redeemed, or no claim is pending — one non-probing answer for all three.
type OwnerClaimInvalidError struct{}

func (e *OwnerClaimInvalidError) Error() string { return "invalid owner-claim token" }

// HandleReservedError renders as 409 with the stable code "handle_reserved": the
// name is held by the OTHER kind of actor — a channel handle for a username, or
// a username for a channel handle.
//
// Accounts and channels share one namespace (migration 0142) because ActivityPub
// gives them one: `@name@domain` is resolved by WebFinger without saying which
// kind of actor it means, and while both could hold `name`, every channel-scoped
// federation feature keyed on that handle silently addressed the wrong actor —
// the rehearsal measured a viewer's block of a colliding handle hiding nothing.
//
// The MESSAGE IS THE SAME for both directions on purpose. Telling an anonymous
// registrant "that name belongs to a channel" — or a creator "that handle
// belongs to an account" — would turn either form into an oracle for the other
// namespace, and neither caller can act on the distinction anyway: the remedy is
// the same word, "pick another name".
type HandleReservedError struct{}

func (e *HandleReservedError) Error() string { return "handle reserved by another actor" }

// OwnerProtectedError renders as 422 with the stable code "owner_protected":
// the target is THE instance owner — the account that redeemed the first-run
// setup token (0104/0131) — and the caller is a different administrator. Vidra
// has no owner ROLE, so without this the person who installed the instance
// could be removed by an admin they promoted themselves.
type OwnerProtectedError struct{}

func (e *OwnerProtectedError) Error() string { return "instance owner protected" }

// OwnerOnlyError renders as 403 with the stable code "owner_only": the caller is
// an administrator but not THE instance owner, and this action is the owner's
// alone. It is an authorization answer rather than a validation one — nothing
// about the request is malformed — and it cannot be expressed by requireRole,
// because Vidra deliberately has no owner ROLE for a router gate to name.
type OwnerOnlyError struct{}

func (e *OwnerOnlyError) Error() string { return "instance owner only" }

// OwnerTargetError renders as 422 with the stable code "owner_target_invalid":
// the account named as the new owner cannot hold the marker — it is not an
// administrator, it is deactivated, it is a tombstone, or it is the caller. The
// marker must sit on an account that can actually sign in and reach the console,
// or the transfer manufactures the unowned instance it exists to prevent.
type OwnerTargetError struct{}

func (e *OwnerTargetError) Error() string { return "invalid ownership-transfer target" }

// OwnerTransferConflictError renders as 409 with the stable code
// "owner_transfer_conflict": another ownership transfer committed first and
// users_single_owner_idx refused this one. Nothing changed.
type OwnerTransferConflictError struct{}

func (e *OwnerTransferConflictError) Error() string { return "ownership transfer conflict" }

// OwnerMustTransferError renders as 422 with the stable code
// "owner_must_transfer": the instance owner tried to close their own account
// while still holding the marker. `users.is_owner` has exactly one slot and only
// the owner can move it, so an owner who deactivates or deletes themselves
// leaves the instance permanently unowned — every administrator equal, the
// owner guards protecting nobody, and `vidra doctor` telling the next operator
// to write an UPDATE by hand. Transfer first, then close.
type OwnerMustTransferError struct{}

func (e *OwnerMustTransferError) Error() string {
	return "instance owner must transfer ownership first"
}

// LastAdminError renders as 422 with the stable code "last_admin": the change
// would leave the instance with no account able to reach its own admin console.
// Recovery from zero admins is a database edit, so it is refused rather than
// warned about.
type LastAdminError struct{}

func (e *LastAdminError) Error() string { return "last active administrator" }

// FeatureDisabledError renders as 403 with the stable code "feature_disabled":
// the instance operator has turned off this feature via the admin
// instance-settings overlay (uploads/imports/live/comments/downloads). Feature names the
// toggle that is off, for logging/diagnostics; the client-facing message is
// generic.
type FeatureDisabledError struct{ Feature string }

func (e *FeatureDisabledError) Error() string { return "feature disabled: " + e.Feature }

// TooManyActiveUploadsError renders as 429 with the stable code
// "too_many_active_uploads": the caller already holds
// UPLOAD_MAX_ACTIVE_SESSIONS_PER_USER active resumable upload sessions
// (UPLOAD-10 / W2.C3 batch guard). It is a backpressure signal, not a failure —
// a batch-upload client queues and retries once an in-flight session completes
// or is cancelled (either frees a slot). Max is the configured cap, for
// diagnostics/logging; the client-facing message is generic.
type TooManyActiveUploadsError struct{ Max int }

func (e *TooManyActiveUploadsError) Error() string {
	return "too many active upload sessions"
}

// PasswordRequiredError renders as 401 with the stable code "password_required":
// the requested video is privacy=password and the caller presented neither owner/
// moderator authority nor a valid playback token (CORE-17 / W1.C2). It is the
// deliberate exception to the 404-for-invisible rule so the watch/embed page can
// render an unlock prompt.
//
// It still carries no SECRET — no token, no hash, no password, and no metadata
// the 401 was hiding. It does carry the video's two public identifiers, so a
// caller who arrived by short code can reach POST /videos/{id}/unlock; see the
// note on ErrorBody.VideoID for why that is not an escalation.
type PasswordRequiredError struct {
	VideoID   string
	ShortCode string
}

func (e *PasswordRequiredError) Error() string { return "password required" }

// SignInRequiredError renders as 401 with the stable code "sign_in_required":
// the video is privacy=internal (visible to any signed-in account of this
// instance) and the caller is anonymous. Like password_required it is a
// deliberate exception to the 404-for-invisible rule, so the watch page can
// offer to sign in; it carries nothing about the video.
type SignInRequiredError struct{}

func (e *SignInRequiredError) Error() string { return "sign in required" }

// ReplaceConflictError renders as 409 with the stable code "replace_conflict"
// (video file replacement, config-parity W14): the target video is not in a
// replaceable state — not published, a transcode of its current source is
// still pending/running, or another replacement is already in flight. Reason
// is a client-safe explanation shown to the caller.
type ReplaceConflictError struct{ Reason string }

func (e *ReplaceConflictError) Error() string { return "replace conflict: " + e.Reason }

// ContactFormDisabledError renders as 409 with the stable code
// "contact_form_disabled": POST /instance/contact was called while the form's
// EFFECTIVE availability is false — the admin toggle is off, no contact email
// is configured, or the deployment has no outbound mail path.
type ContactFormDisabledError struct{}

func (e *ContactFormDisabledError) Error() string { return "contact form disabled" }

// MailNotConfiguredError renders as 503 with the stable code
// "mail_not_configured": an action that CANNOT complete without delivering a
// message was asked for on a deployment with no outbound mail path at all.
//
// It is a typed error rather than a bare echo.NewHTTPError for one reason: 503
// is a 5xx, and the central handler scrubs every 5xx message it has no stable
// code for down to "an unexpected error occurred". That would replace the one
// sentence an operator needs — which variables to set — with nothing, for
// anybody reading the API through curl or a script rather than the admin UI.
//
// Consequence names what the caller was trying to do, because "no mail path" is
// the same fact with two different meanings: a test message that has nowhere to
// go is an operator's problem, and an email change that can never be confirmed
// is a USER's dead end. Empty keeps the admin mail-probe sentence.
type MailNotConfiguredError struct {
	Consequence string
}

func (e *MailNotConfiguredError) Error() string { return "mail is not configured" }

// consequence is the middle clause of the 503 message.
func (e *MailNotConfiguredError) consequence() string {
	if e == nil || e.Consequence == "" {
		return "there is nothing to test"
	}
	return e.Consequence
}

// MailTestFailedError renders as 502 with the stable code "mail_test_failed":
// the admin mail probe was refused by the relay. It carries NO cause on purpose
// — the relay's rejection routinely quotes the recipient address back, and the
// central handler logs whatever it is given. The handler logs the real error
// itself, to the operator's server log, and returns this bare marker so nothing
// with an address in it can reach a response body or a log line twice.
//
// It does carry the machine-readable CLASSIFICATION (mail.Reason) and, for
// SMTP, the port — neither of which is attacker-influenced prose. That is the
// difference between a panel that can say "your host blocks port 587, try 2525
// or an API provider" and one that can only say "it did not work".
type MailTestFailedError struct {
	Reason string
	Port   int
}

func (e *MailTestFailedError) Error() string { return "mail test failed" }

// MailSecretsKeyMissingError renders as 409 with the stable code
// "mail_secrets_key_missing": a mail configuration carrying a credential was
// saved on a deployment with no key-encryption key.
//
// Secrets are stored SEALED OR NOT AT ALL. The alternative — writing a relay
// password or a provider API key in the clear into a queryable table, and into
// every database dump the operator takes — is the outcome this refusal exists to
// make impossible, so it is a 409 the admin can act on rather than a silently
// weaker store. An SMTP relay that needs no password is unaffected and saves
// normally.
type MailSecretsKeyMissingError struct{}

func (e *MailSecretsKeyMissingError) Error() string { return "mail secrets key missing" }

// OIDCSecretsKeyMissingError renders as 409 "oidc_secrets_key_missing": an
// OIDC provider save carried a client secret on a deployment with no KEK. Same
// sealed-or-not-at-all rule as MailSecretsKeyMissingError.
type OIDCSecretsKeyMissingError struct{}

func (e *OIDCSecretsKeyMissingError) Error() string { return "oidc secrets key missing" }

// SearchUnavailableError renders as 503 with the stable code "search_unavailable"
// (search-service W4): a search-history read/delete could not reach vidra-search
// (the service is disabled on this instance or currently unreachable). The
// search-history endpoints surface this honestly rather than silently pretending
// the history is empty or the delete succeeded.
type SearchUnavailableError struct{}

func (e *SearchUnavailableError) Error() string { return "search service unavailable" }

// SessionStoreUnavailableError renders as 503 with the stable code
// "session_store_unavailable": requireAuth could not ASK whether the caller's
// session is still valid, because the database is unreachable, the pool is
// exhausted, or the query timed out.
//
// It is a typed error rather than a bare echo.NewHTTPError for the reason the
// mail one is: the central handler scrubs every 5xx message unless a stable code
// was already chosen, and a generic "an unexpected error occurred" here is
// exactly the answer this whole change exists to remove. The code is more
// specific than service_unavailable on purpose — it is the one 503 a client must
// NOT react to by discarding its session.
//
// It carries no detail of its own. The driver's error (which can hold a DSN)
// stays in the operator's log, where the 5xx branch already writes it.
type SessionStoreUnavailableError struct{}

func (e *SessionStoreUnavailableError) Error() string { return "session store unavailable" }

// ATProtoLoginError renders an ATProto identity-login failure with a stable,
// snake_case code at the given status (503 atproto_disabled, 422 invalid_handle,
// 502 atproto_resolution_failed / atproto_upstream). It carries only safe machine
// codes — never an upstream body, token, PKCE verifier, or DPoP key.
type ATProtoLoginError struct {
	Status  int
	Code    string
	Message string
}

func (e *ATProtoLoginError) Error() string { return e.Code }

// OAuthUpstreamError renders an OIDC login failure that is the PROVIDER's
// fault, not the caller's, with a stable snake_case code at 502:
// "oauth_provider_unavailable" (discovery could not reach the issuer, so the
// login never started) and "oauth_exchange_failed" (the code exchange or
// id_token verification failed upstream).
//
// It exists because both are 5xx, and the central handler scrubs 5xx messages
// to "an unexpected error occurred" — correct for a panic, useless here. Without
// a typed code an operator whose IdP is down, whose client secret is wrong, or
// whose clock has drifted past the id_token's expiry sees the same opaque
// answer as a crash, and the frontend cannot tell "your provider is
// unreachable" from "this instance is broken". ATProto identity login already
// carries typed upstream codes (ATProtoLoginError); this is the OIDC half.
//
// It carries only safe machine codes and a generic sentence — never an upstream
// body, a token, the PKCE verifier, or the client secret.
type OAuthUpstreamError struct {
	Status  int
	Code    string
	Message string
}

func (e *OAuthUpstreamError) Error() string { return e.Code }

// ForeignMediaLayoutError renders as 409 with the stable code
// "foreign_media_layout": the bucket adoption was refused because this install
// references media stored under ANOTHER system's key layout (the signature of a
// reference-mode import, which points STORAGE_* at a bucket a live instance may
// still be serving from). It needs a code of its own precisely because the
// product's "unowned" state invites an operator to adopt, and this is the one
// case where doing so arms an irreversible sweep against somebody else's files.
type ForeignMediaLayoutError struct{}

func (e *ForeignMediaLayoutError) Error() string { return "foreign media layout" }

// PlatformImportNotConfiguredError, ChannelSyncNotConfiguredError and
// AutoCaptionsNotConfiguredError are the same shape as LiveNotConfiguredError:
// a capability whose SETTING may be on but whose deployment prerequisite is
// absent, refused with a sentence that names the variable to set. A17 and A27
// measured all three as bare echo.NewHTTPError 503s, which the central 5xx
// scrubber replaced with "an unexpected error occurred" — so the operator
// sentence existed in the source and reached nobody.
type PlatformImportNotConfiguredError struct{}

func (e *PlatformImportNotConfiguredError) Error() string {
	return "platform-URL import is not configured"
}

type ChannelSyncNotConfiguredError struct{}

func (e *ChannelSyncNotConfiguredError) Error() string {
	return "channel auto-sync is not configured"
}

type AutoCaptionsNotConfiguredError struct{}

func (e *AutoCaptionsNotConfiguredError) Error() string {
	return "auto-captioning is not configured"
}

// LiveNotConfiguredError renders as 503 with the stable code
// "live_not_configured": the live_enabled SETTING is on but this deployment has
// no RTMP ingest plane (LIVE_RTMP_URL is empty), so there is nowhere for a
// streamer to publish. It is the missing-BOOT-capability half of the live gate
// — the runtime toggle being off stays 403 feature_disabled — matching the
// yt-dlp and Whisper 503s beside it.
//
// It is a typed error rather than a bare echo.NewHTTPError for the reason the
// mail one is: 503 is a 5xx and the central handler scrubs every 5xx message it
// has no stable code for, which would replace the one sentence naming the
// variable to set with "an unexpected error occurred".
type LiveNotConfiguredError struct{}

func (e *LiveNotConfiguredError) Error() string { return "live ingest is not configured" }

// IPFSDisabledError renders as 503 with the stable code "ipfs_disabled": the
// hybrid IPFS media mirror (fix_plan P19) is off (IPFS_ENABLED=false) on this
// instance, so the admin IPFS endpoints have nothing to report. Mirrors the
// PeerTube-import "not configured" 503 pattern.
type IPFSDisabledError struct{}

func (e *IPFSDisabledError) Error() string { return "ipfs mirroring is not enabled" }

// storageUnavailableMessage is the operator sentence a storage refusal answers
// with, one per class (see internal/storage.ErrorClass).
//
// It is built from the CLASS and never from the provider's error, which is the
// whole point: `storage: s3: put "web-videos/<uuid>.mp4": Access Denied.` names
// a bucket layout, a video id and a vendor, and A24 measured it reaching the
// server log while the uploader got "an unexpected error occurred". These
// sentences carry no bucket name, no key and no provider text, and they survive
// the 5xx scrubber because the case above sets a stable code — the A17 idiom
// (see LiveNotConfiguredError).
//
// They name the fix, not just the fault, because on a self-hosted instance the
// person who hits this is very often the person who can fix it.
func storageUnavailableMessage(class storage.ErrorClass) string {
	switch class {
	case storage.ClassWriteDenied:
		return "this instance's media store refused to accept the file: the configured credential can read the store but not write to it, so nothing can be uploaded, generated or transcoded until that is fixed. Grant the storage key permission to put and delete objects (on Backblaze B2, writeFiles and deleteFiles are granted separately), or check that the configured bucket is the one the key is scoped to, then retry — nothing was stored and nothing was lost"
	case storage.ClassQuotaExceeded:
		return "this instance's media store has no room left — its bucket quota or its disk is full — so the file could not be stored. Free space or raise the quota, then retry: nothing was stored and nothing was lost"
	case storage.ClassUnreachable:
		return "this instance cannot reach its media store right now, so the file could not be stored. This is usually a network path or an endpoint setting rather than anything about the file; retry shortly — nothing was stored and nothing was lost"
	default:
		return "this instance's media store could not accept the file, so nothing was stored. The server log for this request has the store's own answer"
	}
}

// codeForStatus maps an HTTP status to a stable, snake_case error code. Unknown
// statuses fall back to a generic code derived from the class.
//
// TWIN: vidra-search internal/api/errors.go codeForStatus — keep in sync. A
// client that handles "rate_limited" from one service must get the same string
// from the other.
func codeForStatus(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "bad_request"
	case http.StatusUnauthorized:
		return "unauthorized"
	case http.StatusForbidden:
		return "forbidden"
	case http.StatusNotFound:
		return "not_found"
	case http.StatusMethodNotAllowed:
		return "method_not_allowed"
	case http.StatusConflict:
		return "conflict"
	case http.StatusRequestEntityTooLarge:
		return "request_entity_too_large"
	case http.StatusUnprocessableEntity:
		return "unprocessable_entity"
	case http.StatusTooManyRequests:
		return "rate_limited"
	case http.StatusServiceUnavailable:
		return "service_unavailable"
	case http.StatusNotImplemented:
		return "not_implemented"
	case http.StatusInternalServerError:
		return "internal_error"
	}
	switch {
	case status >= 500:
		return "server_error"
	case status >= 400:
		return "client_error"
	default:
		return "error"
	}
}

// StepUpRequiredError renders as 403 with the stable code "step_up_required":
// the request needs a fresh provider re-authentication and did not carry a
// usable one (none supplied, or spent, expired, or issued to another session or
// account — deliberately one answer for all of them, so a caller cannot probe
// which). Providers names which sign-ins can satisfy it, so the client can
// offer the right button instead of a dead refusal.
type StepUpRequiredError struct {
	Providers []string
}

func (e *StepUpRequiredError) Error() string { return "step_up_required" }

// StepUpNotLinkedError renders as 422 "step_up_provider_not_linked": a step-up
// was started with a provider this account has no identity for. Refused at the
// START rather than after the round trip, so the user is not walked through a
// consent screen for an assertion that could never authorise anything.
type StepUpNotLinkedError struct {
	Provider string
}

func (e *StepUpNotLinkedError) Error() string { return "step_up_provider_not_linked" }

// PasswordAlreadySetError renders as 422 "password_already_set": the
// set-a-first-password route was used on an account that has one. It is a
// routing answer, not an authorisation failure — the change route, which
// re-verifies the current password, is the correct door, and letting a step-up
// bypass a password the user DOES have would be a takeover primitive.
type PasswordAlreadySetError struct{}

func (e *PasswordAlreadySetError) Error() string { return "password_already_set" }

// OAuthIdentityClaimedError renders as 409 "identity_belongs_to_another_account":
// the verified provider subject is already linked to a DIFFERENT local account.
//
// It is a REFUSAL and never a move. A05 measured the alternative: the callback
// was session-blind, so a signed-in user who authenticated as another provider
// user was silently switched to that other account. Re-pointing an identity is
// the same act with the pieces in the other order, and neither is something a
// person asked for by clicking "Connect".
type OAuthIdentityClaimedError struct{}

func (e *OAuthIdentityClaimedError) Error() string { return "identity_belongs_to_another_account" }

// OAuthProviderLinkedError renders as 422 "provider_already_linked": this
// account already holds an identity for this provider (the (user_id, provider)
// unique index). Answered at the link START where it can be, so a person is not
// walked through a consent screen to be refused at the end of it.
type OAuthProviderLinkedError struct{}

func (e *OAuthProviderLinkedError) Error() string { return "provider_already_linked" }

// OAuthNotConfiguredError renders as 503 "oauth_not_configured": this instance
// has no OIDC providers at all (OAUTH_PROVIDERS unset).
//
// A05 recorded the begin route answering 404 here, which is coherent — the
// provider genuinely does not exist — but it is the wrong SHAPE: 404 is what a
// typo in a provider name deserves, and a client cannot tell "you asked for a
// provider this instance does not have" from "this instance does single sign-on
// not at all". ATProto's disabled path already answers a typed 503; this is the
// OIDC half of the same posture. An unknown name on an instance that HAS
// providers stays 404.
type OAuthNotConfiguredError struct{}

func (e *OAuthNotConfiguredError) Error() string { return "oauth_not_configured" }

// AdminCreateRolledBackError renders a failed POST /admin/users whose account
// had already been inserted. It carries its own message because the central
// handler scrubs every 5xx without a stable code, and this message is the only
// thing telling the admin whether the account was deactivated or may still be
// active.
type AdminCreateRolledBackError struct {
	Status  int
	Message string
}

func (e *AdminCreateRolledBackError) Error() string { return e.Message }
