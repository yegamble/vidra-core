package httpapi

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v5"

	"github.com/vidra/vidra-core/internal/delivery"
)

// A media route fails in more shapes than *echo.HTTPError — the typed errors
// the renderer turns into 403 and 503, wrapped errors, plain ones — and every
// one of them used to leave the lifetime of its answer to the cache.
func TestUnstorableErrorsCoversEveryErrorShape(t *testing.T) {
	e := echo.New()
	for _, tc := range []struct {
		name string
		err  error
		set  string
		want string
	}{
		{"downloads disabled (403)", &FeatureDisabledError{Feature: "downloads"}, "", delivery.CacheNoStore},
		{"download busy (503)", &DownloadBusyError{}, "", delivery.CacheNoStore},
		{"download unavailable (503)", &DownloadUnavailableError{}, "", delivery.CacheNoStore},
		{"a wrapped not-found", fmt.Errorf("w: %w", echo.NewHTTPError(http.StatusNotFound, "video not found")), "", delivery.CacheNoStore},
		{"a plain error", errors.New("storage: connection reset"), "", delivery.CacheNoStore},
		{"the handler chose a policy", echo.NewHTTPError(http.StatusNotFound, "no avatar"), delivery.CacheShortLived, delivery.CacheShortLived},
		{"success", nil, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c := e.NewContext(httptest.NewRequest(http.MethodGet, "/probe", nil), rec)
			err := unstorableErrors(func(c *echo.Context) error {
				if tc.set != "" {
					c.Response().Header().Set("Cache-Control", tc.set)
				}
				return tc.err
			})(c)
			if err != tc.err {
				t.Fatalf("returned %v, want the handler's own error untouched", err)
			}
			if got := rec.Header().Get("Cache-Control"); got != tc.want {
				t.Fatalf("Cache-Control = %q, want %q", got, tc.want)
			}
		})
	}
}
