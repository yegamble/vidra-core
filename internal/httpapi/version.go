package httpapi

import (
	"net/http"

	"github.com/labstack/echo/v5"
)

// versionResponse is returned by GET /version.
type versionResponse struct {
	Name      string `json:"name"`
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	BuildDate string `json:"build_date"`
	Go        string `json:"go"`
}

// handleVersion reports the running build's version metadata. It performs no
// dependency checks and is safe to call unauthenticated; it exposes only build
// information, never secrets or configuration. The edge routes it publicly, so
// on a white-labelled instance every field is empty (see publicBuildIdentity);
// an operator reads their own build from /schemaz on loopback instead.
func (s *Server) handleVersion(c *echo.Context) error {
	return c.JSON(http.StatusOK, s.publicBuildIdentity())
}
