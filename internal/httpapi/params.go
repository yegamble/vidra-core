package httpapi

import (
	"net/http"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
)

// pathUUID parses a UUID path parameter, answering 404 with the caller's
// entity-specific message when it is absent, malformed, or not spelled
// canonically.
//
// The 404 (rather than the 400 a malformed id would otherwise deserve) is
// deliberate and must stay: a route that answered 400 for "not a UUID" and 404
// for "no such row" would let an unauthenticated caller distinguish a
// well-formed id that does not exist from one that does, which is the same
// existence leak the 404-instead-of-403 convention elsewhere exists to close.
// The few admin routes that DO return 400 are behind requireRole, where the
// caller is already trusted to know what exists.
//
// Only the canonical spelling — 36 characters, lower-case hex, dashed — is an
// id. uuid.Parse also reads upper- and mixed-case hex, the undashed 32-hex
// form, a braced form and a "urn:uuid:" prefix, so one row used to answer under
// an unbounded number of URLs. A cache keyed on the URL (the browser's, or an
// edge in front of the media routes) stored each spelling separately and paid
// a separate origin read for the same bytes, and nothing carried in the query
// string can constrain the path. Every URL this server builds uses
// uuid.String(), which is the canonical form, so no client it produced a link
// for is affected. The other spellings get the malformed-id answer rather than
// a redirect: they must stay indistinguishable from an id that never parsed.
func pathUUID(c *echo.Context, param, notFoundMsg string) (uuid.UUID, error) {
	raw := c.Param(param)
	id, err := uuid.Parse(raw)
	if err != nil || id.String() != raw {
		return uuid.Nil, echo.NewHTTPError(http.StatusNotFound, notFoundMsg)
	}
	return id, nil
}
