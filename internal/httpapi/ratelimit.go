package httpapi

import (
	"net/http"
	"net/netip"
	"strconv"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/vidra/vidra-core/internal/admin"
	"github.com/vidra/vidra-core/internal/observability"
	"github.com/vidra/vidra-core/internal/ratelimit"
)

// limitRule is one budget's policy: everything the five rate-limit middlewares
// below actually differ by. The mechanics they share — fail open, the
// X-RateLimit-* headers, the Retry-After floor, the 429 envelope — live once, in
// limitBy.
type limitRule struct {
	// resolve picks the limiter and the key to charge for this request.
	// Returning ok=false passes the request through UNLIMITED: either no limiter
	// was wired (an embedder that never configured this budget) or the request
	// carries no principal for a per-user budget. Both are deliberate
	// passthroughs, not denials.
	resolve func(c *echo.Context) (limiter *ratelimit.Limiter, key string, ok bool)
	// unavailable is the warning logged when the backing store errors and the
	// request is let through. One line per budget so the log says which one.
	unavailable string
	// denied is the client-visible message on the 429.
	denied string
	// auditReason, when non-empty, records an ActionRateLimited audit event on
	// denial carrying it. Only the budgets guarding credentials, mail and
	// the public contact form audit; the general and attachment budgets are
	// ordinary throttles and would only add noise.
	auditReason string
	// auditActor supplies the actor id for that event ("" for IP-keyed budgets,
	// where there is no authenticated principal to name).
	auditActor func(c *echo.Context) string
}

// limitBy enforces one budget. It FAILS OPEN on the limiter's backing store
// failing (e.g. Redis unreachable) — the request is allowed and the error is
// logged — so a Redis blip degrades protection rather than availability. Denied
// requests get a 429 rate_limited envelope with Retry-After.
//
// Retry-After is floored at 1: a sub-second window would otherwise emit
// "Retry-After: 0", which clients read as "retry immediately".
func (s *Server) limitBy(rule limitRule) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			limiter, key, ok := rule.resolve(c)
			if !ok {
				return next(c)
			}
			res, err := limiter.Allow(c.Request().Context(), key)
			if err != nil {
				s.logger.Warn(rule.unavailable,
					"error", err,
					"path", c.Path(),
					"request_id", c.Response().Header().Get(echo.HeaderXRequestID),
				)
				return next(c)
			}

			h := c.Response().Header()
			h.Set("X-RateLimit-Limit", strconv.Itoa(res.Limit))
			h.Set("X-RateLimit-Remaining", strconv.Itoa(res.Remaining))
			h.Set("X-RateLimit-Reset", strconv.Itoa(int(res.Reset.Seconds())))

			if !res.Allowed {
				retry := int(res.RetryAfter.Seconds())
				if retry < 1 {
					retry = 1
				}
				h.Set("Retry-After", strconv.Itoa(retry))
				if rule.auditReason != "" {
					actor := ""
					if rule.auditActor != nil {
						actor = rule.auditActor(c)
					}
					s.audit(c, observability.ActionRateLimited, observability.ResultFailure, actor, rule.auditReason)
				}
				return echo.NewHTTPError(http.StatusTooManyRequests, rule.denied)
			}
			return next(c)
		}
	}
}

// rateLimit returns middleware that enforces the limiter per client IP and sets
// standard X-RateLimit-* headers.
//
// It carries TWO budgets on one mount. Media GETs (mediaRouteTemplates) are
// cheap, cacheable blob reads that a single page view fans out ~20 of — plus
// ~10 HLS segments a minute during playback — so charging them to the general
// API budget 429s an ordinary viewer inside their first minute. They are keyed
// separately ("media:" vs "ip:") against s.mediaLimit, so a segment burst can
// never spend the budget the same caller needs for real API calls, and the two
// ceilings can be tuned independently (RATE_LIMIT_REQUESTS /
// MEDIA_RATE_LIMIT_REQUESTS). s.mediaLimit falls back to the general limiter
// when none was wired, so an embedder that only sets WithRateLimiter keeps the
// old behaviour apart from the key prefix.
//
// The client IP itself comes from the Echo IPExtractor installed in New(), which
// only honours X-Forwarded-For from loopback/private hops — see the comment
// there. Without that, this and every other per-IP budget is header-spoofable.
func (s *Server) rateLimit(limiter *ratelimit.Limiter) echo.MiddlewareFunc {
	return s.limitBy(limitRule{
		resolve: func(c *echo.Context) (*ratelimit.Limiter, string, bool) {
			// Locals, never the captured parameter: reassigning `limiter` here
			// would permanently swap the general limiter for the media one on the
			// first media request.
			active, key := limiter, "ip:"+c.RealIP()
			if isMediaRoute(c) && s.mediaLimit != nil {
				active, key = s.mediaLimit, "media:"+c.RealIP()
			}
			// One-click unsubscribe is pressed by mailbox providers from shared
			// pools, in a burst right after a mailing, and behind a CDN without
			// TRUSTED_PROXY_CIDRS every such call shares the edge IP with all
			// other API traffic. A 429 there is the worst outcome: the provider
			// tells the user they unsubscribed and nothing was written. So it
			// draws on the large budget (MEDIA_RATE_LIMIT_REQUESTS, no new knob)
			// under its own key, and spends none of the general one. Abuse of a
			// valid link is bounded separately: repeat calls do no write.
			if isUnsubscribeRoute(c) && s.mediaLimit != nil {
				active, key = s.mediaLimit, "unsub:"+c.RealIP()
			}
			return active, key, true
		},
		unavailable: "rate limiter unavailable, failing open",
		denied:      "rate limit exceeded",
	})
}

// attachmentUploadRateLimit throttles DM attachment uploads PER USER (not per
// IP). DM attachments do not count against the storage quota (messaging-v2.md
// D6), so this is the compensating anti-abuse control. It is a no-op passthrough
// when no attachment limiter is configured (e.g. unit tests) or the request did
// not carry an authenticated principal (requireAuth runs first, so that is only a
// defensive fallback).
func (s *Server) attachmentUploadRateLimit() echo.MiddlewareFunc {
	return s.limitBy(limitRule{
		resolve: func(c *echo.Context) (*ratelimit.Limiter, string, bool) {
			if s.attachmentLimit == nil {
				return nil, "", false
			}
			userID, _, ok := principalFromContext(c)
			if !ok {
				return nil, "", false
			}
			return s.attachmentLimit, "dm-attach:" + userID.String(), true
		},
		unavailable: "attachment rate limiter unavailable, failing open",
		denied:      "attachment upload rate limit exceeded",
	})
}

// contactRateLimit throttles the public contact form (POST /instance/contact)
// with its own dedicated budget — 1 request per IP per hour in production
// (wired in cmd/api) — keyed independently ("contact:" + client IP) so the
// general API budget is untouched. It follows the authRateLimit pattern: an
// audit event on denial (never the message or any address), 429 + Retry-After,
// and FAIL OPEN when the backing store is down.
func (s *Server) contactRateLimit(limiter *ratelimit.Limiter) echo.MiddlewareFunc {
	return s.limitBy(limitRule{
		resolve: func(c *echo.Context) (*ratelimit.Limiter, string, bool) {
			return limiter, "contact:" + c.RealIP(), true
		},
		unavailable: "contact rate limiter unavailable, failing open",
		denied:      "rate limit exceeded",
		auditReason: "contact_rate_limited",
	})
}

// mailTestRateLimit throttles the admin mail probe (POST /admin/mail/test) PER
// ADMIN USER, on its own budget — 3 per hour in production wiring. The endpoint
// always mails the instance's own contact address, so this is not an anti-relay
// control; it exists because a browser tab stuck in a retry loop is enough to
// get a domain throttled or blacklisted by its own relay, and that failure
// arrives days later as "password resets stopped working".
//
// It follows the contact limiter exactly: a no-op passthrough when no limiter
// is wired, an audit event on denial (never an address), 429 + Retry-After, and
// FAIL OPEN when the backing store is down. Keyed by user id, not IP: two
// admins behind one office address should not fight over one budget.
func (s *Server) mailTestRateLimit() echo.MiddlewareFunc {
	return s.limitBy(limitRule{
		resolve: func(c *echo.Context) (*ratelimit.Limiter, string, bool) {
			if s.mailTestLimit == nil {
				return nil, "", false
			}
			userID, _, ok := principalFromContext(c)
			if !ok {
				// requireAuth runs first, so this is only a defensive fallback.
				return nil, "", false
			}
			return s.mailTestLimit, "mail-test:" + userID.String(), true
		},
		unavailable: "mail test rate limiter unavailable, failing open",
		denied:      "you have sent several test messages recently; wait before sending another",
		auditReason: "mail_test_rate_limited",
		auditActor: func(c *echo.Context) string {
			userID, _, _ := principalFromContext(c)
			return userID.String()
		},
	})
}

// authRateLimit is a stricter limiter for the sensitive auth endpoints. It keys
// independently of the general limiter ("auth:" + client IP) so credential
// stuffing on login/register/confirm endpoints is throttled without touching the
// general API budget. On denial it records an audit event (never the credentials)
// and returns 429. Like the general limiter it FAILS OPEN if the store is down.
func (s *Server) authRateLimit(limiter *ratelimit.Limiter) echo.MiddlewareFunc {
	return s.limitBy(limitRule{
		resolve: func(c *echo.Context) (*ratelimit.Limiter, string, bool) {
			return limiter, "auth:" + limiterIPKey(c.RealIP()), true
		},
		unavailable: "auth rate limiter unavailable, failing open",
		denied:      "rate limit exceeded",
		auditReason: "auth_rate_limited",
	})
}

// adminPasswordStepUpMW is the chain for an admin-only route that re-verifies
// the CALLER's password: the strict auth limiter first (supplying a password
// makes the route a guessing surface exactly like login), then auth and the
// admin role. One slice, so every such route is throttled the same way.
func (s *Server) adminPasswordStepUpMW() []echo.MiddlewareFunc {
	mw := []echo.MiddlewareFunc{}
	if s.authLimit != nil {
		mw = append(mw, s.authRateLimit(s.authLimit))
	}
	return append(mw, s.requireAuth, s.requireRole(admin.RoleAdmin))
}

// Bulk video actions: 10 requests per user per minute. Each request may run the
// whole delete/update pipeline (federation, search, storage) for 100 videos, so
// the general per-IP budget alone is far too loose. No existing per-user write
// limiter fit, so this one is dedicated and always on (in-memory default).
const (
	defaultBulkVideosRateLimit  = 10
	defaultBulkVideosRateWindow = time.Minute
)

// A remote-video vote change queues one or two signed deliveries to another
// instance, so writes carry a per-user budget on top of the API-wide one.
const (
	defaultRemoteRatingRateLimit  = 30
	defaultRemoteRatingRateWindow = time.Minute
)

// remoteRatingRateLimit throttles PUT/DELETE /remote-videos/{id}/rating PER
// USER. It runs after requireAuth.
func (s *Server) remoteRatingRateLimit() echo.MiddlewareFunc {
	return s.limitBy(limitRule{
		resolve: func(c *echo.Context) (*ratelimit.Limiter, string, bool) {
			userID, _, ok := principalFromContext(c)
			if !ok || s.remoteRatingLimit == nil {
				return nil, "", false
			}
			return s.remoteRatingLimit, "remote-rating:" + userID.String(), true
		},
		unavailable: "remote rating rate limiter unavailable, failing open",
		denied:      "too many rating changes; wait a minute and try again",
	})
}

// A remote-video view ping can queue a signed delivery to another instance, so
// it carries a per-IP budget on top of the API-wide one (the federation service
// also caps Views per origin per hour).
const (
	defaultRemoteViewRateLimit  = 60
	defaultRemoteViewRateWindow = time.Minute
)

// remoteViewRateLimit throttles POST /remote-videos/{id}/view PER CLIENT IP
// (an IPv6 client by its /64), signed in or not.
func (s *Server) remoteViewRateLimit() echo.MiddlewareFunc {
	return s.limitBy(limitRule{
		resolve: func(c *echo.Context) (*ratelimit.Limiter, string, bool) {
			if s.remoteViewLimit == nil {
				return nil, "", false
			}
			return s.remoteViewLimit, "remote-view:" + limiterIPKey(c.RealIP()), true
		},
		unavailable: "remote view rate limiter unavailable, failing open",
		denied:      "too many view pings; wait a minute and try again",
	})
}

// bulkVideosRateLimit throttles POST /me/videos/bulk PER USER, in the style of
// mailTestRateLimit. It runs after requireAuth.
func (s *Server) bulkVideosRateLimit() echo.MiddlewareFunc {
	return s.limitBy(limitRule{
		resolve: func(c *echo.Context) (*ratelimit.Limiter, string, bool) {
			userID, _, ok := principalFromContext(c)
			if !ok || s.bulkVideosLimit == nil {
				return nil, "", false
			}
			return s.bulkVideosLimit, "bulk-videos:" + userID.String(), true
		},
		unavailable: "bulk video rate limiter unavailable, failing open",
		denied:      "too many bulk actions; wait a minute and try again",
	})
}

// PeerTube archive import: 3 requests per user per hour. Each request parses a
// zip and runs the create path for up to 150 rows, so a per-user budget sits
// under the general per-IP one.
const (
	defaultPeerTubeImportRateLimit  = 3
	defaultPeerTubeImportRateWindow = time.Hour
)

// peertubeImportRateLimit throttles POST /me/import/peertube PER USER. It runs
// after requireAuth.
func (s *Server) peertubeImportRateLimit() echo.MiddlewareFunc {
	return s.limitBy(limitRule{
		resolve: func(c *echo.Context) (*ratelimit.Limiter, string, bool) {
			userID, _, ok := principalFromContext(c)
			if !ok || s.peertubeImportLimit == nil {
				return nil, "", false
			}
			return s.peertubeImportLimit, "peertube-import:" + userID.String(), true
		},
		unavailable: "peertube import rate limiter unavailable, failing open",
		denied:      "too many imports; try again later",
	})
}

// Identity-image uploads (account, channel and instance avatars, banners and
// logos): 10 per user per minute, one budget across all of those routes. Each
// upload is decoded and re-encoded (identity_image_normalize.go), which costs
// far more CPU than an ordinary API write, so a per-user budget sits under the
// general per-IP one. Ten leaves room to set every image an account and its
// channel have, plus a few retries, in one sitting.
const (
	defaultIdentityImageRateLimit  = 10
	defaultIdentityImageRateWindow = time.Minute
)

// identityImageRateLimit throttles identity-image uploads PER USER, admins
// included. It runs after requireAuth, requireRole (instance routes) and the
// scanner gate, and before the body is read. A no-op when RATE_LIMIT_ENABLED is
// off, which leaves the limiter unwired.
func (s *Server) identityImageRateLimit() echo.MiddlewareFunc {
	return s.limitBy(limitRule{
		resolve: func(c *echo.Context) (*ratelimit.Limiter, string, bool) {
			userID, _, ok := principalFromContext(c)
			if !ok || s.identityImageLimit == nil {
				return nil, "", false
			}
			return s.identityImageLimit, "identity-image:" + userID.String(), true
		},
		unavailable: "identity image rate limiter unavailable, failing open",
		denied:      "too many image uploads; wait a minute and try again",
	})
}

// limiterIPKey collapses an IPv6 address to its /64 for rate-limit keying: a
// single IPv6 host controls a /64 (or far more) of source addresses, so keying
// on the full address gives an attacker an effectively unlimited budget. IPv4
// and unparseable values are returned unchanged.
func limiterIPKey(raw string) string {
	addr, err := netip.ParseAddr(raw)
	if err != nil || addr.Unmap().Is4() {
		return raw
	}
	p, _ := addr.Prefix(64)
	return p.String()
}
