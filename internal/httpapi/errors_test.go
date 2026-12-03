package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v5"

	"github.com/vidra/vidra-core/internal/storage"
)

func TestErrorEnvelopeNotFound(t *testing.T) {
	srv := New(testConfig(), nil, nil)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/does-not-exist", nil)
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	var body ErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if body.Error.Code != "not_found" {
		t.Errorf("code = %q, want not_found", body.Error.Code)
	}
	if body.Error.Message == "" {
		t.Error("message is empty")
	}
	if body.Error.RequestID == "" {
		t.Error("request_id is empty; RequestID middleware should populate it")
	}
}

// TestErrorEnvelopeHidesInternalDetail asserts a 5xx never leaks the underlying
// error message to the client.
func TestErrorEnvelopeHidesInternalDetail(t *testing.T) {
	srv := New(testConfig(), nil, nil)
	srv.echo.GET("/boom", func(c *echo.Context) error {
		return echo.NewHTTPError(http.StatusInternalServerError, "leaky secret detail")
	})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/boom", nil)
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "leaky secret detail") {
		t.Errorf("response leaked internal detail: %s", rec.Body.String())
	}
	var body ErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if body.Error.Code != "internal_error" {
		t.Errorf("code = %q, want internal_error", body.Error.Code)
	}
}

func TestCodeForStatus(t *testing.T) {
	cases := map[int]string{
		http.StatusBadRequest:          "bad_request",
		http.StatusUnauthorized:        "unauthorized",
		http.StatusForbidden:           "forbidden",
		http.StatusNotFound:            "not_found",
		http.StatusConflict:            "conflict",
		http.StatusTooManyRequests:     "rate_limited",
		http.StatusInternalServerError: "internal_error",
		http.StatusBadGateway:          "server_error",
		http.StatusTeapot:              "client_error",
	}
	for status, want := range cases {
		if got := codeForStatus(status); got != want {
			t.Errorf("codeForStatus(%d) = %q, want %q", status, got, want)
		}
	}
}

// TestHandleReservedRendersOneConflictForBothKinds pins SC1's HTTP shape: 409
// with the stable code `handle_reserved`, and — the part that is a decision
// rather than a detail — a message that does not say which kind of actor holds
// the name.
//
// Saying so would make each form an oracle for the other namespace: an anonymous
// registration form that reports "that name belongs to a channel" enumerates
// channels, and a channel-creation form that reports "that belongs to an
// account" enumerates accounts. Neither caller can act on the distinction
// anyway — the remedy is the same word.
func TestHandleReservedRendersOneConflictForBothKinds(t *testing.T) {
	srv := New(testConfig(), nil, nil)
	e := srv.Handler()
	srv.echo.GET("/test-account-side", func(*echo.Context) error { return &HandleReservedError{} })
	srv.echo.GET("/test-channel-side", func(*echo.Context) error { return &HandleReservedError{} })

	var bodies []ErrorResponse
	for _, path := range []string{"/test-account-side", "/test-channel-side"} {
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusConflict {
			t.Fatalf("%s status = %d, want 409; body=%s", path, rec.Code, rec.Body.String())
		}
		var body ErrorResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s unmarshal: %v", path, err)
		}
		if body.Error.Code != "handle_reserved" {
			t.Errorf("%s code = %q, want handle_reserved", path, body.Error.Code)
		}
		for _, leak := range []string{"channel", "account", "username"} {
			if strings.Contains(strings.ToLower(body.Error.Message), leak+" named") {
				t.Errorf("%s message names the holding kind: %q", path, body.Error.Message)
			}
		}
		bodies = append(bodies, body)
	}
	if bodies[0].Error.Message != bodies[1].Error.Message {
		t.Errorf("the two directions must answer identically:\n  %q\n  %q",
			bodies[0].Error.Message, bodies[1].Error.Message)
	}
}

// TestClientCancelIsNot5xx: a viewer's player aborting a request (HLS playlist
// or segment, mid-read) cancels the REQUEST context, and the handler returns
// that error. It must be recorded as 499 (client closed request), never as a
// server 500 -- but only when the request context itself was cancelled.
func TestClientCancelIsNot5xx(t *testing.T) {
	const key = "web-videos/3f2b8c1e-5a47-4d9e-9b1f-0c6d2e7a8b90.mp4"
	canceled := func(c *echo.Context) error { return fmt.Errorf("read playlist: %w", context.Canceled) }
	cases := []struct {
		name      string
		handler   echo.HandlerFunc
		cancelled bool // the CLIENT hung up (request context cancelled)
		status    int
		code      string
		level     string // "" = no request-failed error line expected
	}{
		{"client abort", canceled, true, 499, "client_closed_request", "INFO"},
		{"client abort wrapped in a storage.Error (the real HLS path)", func(c *echo.Context) error {
			return &storage.Error{Class: storage.ClassUnreachable, Op: "open", Err: fmt.Errorf("get %q: %w", key, context.Canceled)}
		}, true, 499, "client_closed_request", "INFO"},
		{"internal cancel, client still connected", canceled, false, 500, "internal_error", "ERROR"},
		{"request deadline stays 503", func(c *echo.Context) error {
			return fmt.Errorf("slow: %w", context.DeadlineExceeded)
		}, false, 503, "request_timeout", "ERROR"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			srv := New(testConfig(), nil, nil, WithLogger(slog.New(slog.NewJSONHandler(&logs, nil))))
			srv.echo.GET("/h", tc.handler)
			req := httptest.NewRequest(http.MethodGet, "/h", nil)
			if tc.cancelled {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				req = req.WithContext(ctx)
			}
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d", rec.Code, tc.status)
			}
			var body ErrorResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if body.Error.Code != tc.code {
				t.Errorf("code = %q, want %q", body.Error.Code, tc.code)
			}
			// The access-log line ("request") carries the level the status earned.
			var got string
			for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
				var rec map[string]any
				if json.Unmarshal([]byte(line), &rec) == nil && rec["msg"] == "request" {
					got, _ = rec["level"].(string)
				}
			}
			if got != tc.level {
				t.Errorf("request log level = %q, want %q\n%s", got, tc.level, logs.String())
			}
			if tc.status == 499 && strings.Contains(logs.String(), key) {
				t.Errorf("a 499 log line leaked the object key:\n%s", logs.String())
			}
		})
	}
}
