package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
)

// TestPathUUIDAcceptsOnlyTheCanonicalSpelling pins the one-resource-one-URL
// rule at the shared seam. The UUID parser reads several spellings of one id;
// every one of them used to name the same resource, so a cache keyed on the
// URL held one entry — and paid one origin read — per spelling.
func TestPathUUIDAcceptsOnlyTheCanonicalSpelling(t *testing.T) {
	const canonical = "3f2a9c1e-7b4d-4e8a-9c0f-1a2b3c4d5e6f"
	want := uuid.MustParse(canonical)

	parse := func(raw string) (uuid.UUID, error) {
		c := echo.New().NewContext(httptest.NewRequest(http.MethodGet, "/", nil), httptest.NewRecorder())
		c.SetPathValues(echo.PathValues{{Name: "id", Value: raw}})
		return pathUUID(c, "id", "thing not found")
	}

	got, err := parse(canonical)
	if err != nil || got != want {
		t.Fatalf("canonical id = (%v, %v), want (%v, nil)", got, err, want)
	}

	// The reference rejection: what an id that is not a UUID at all answers.
	_, malformed := parse("not-a-uuid")
	var ref *echo.HTTPError
	if !errors.As(malformed, &ref) || ref.Code != http.StatusNotFound {
		t.Fatalf("malformed id error = %v, want a 404 HTTPError", malformed)
	}

	for name, raw := range map[string]string{
		"upper-case":       strings.ToUpper(canonical),
		"one upper digit":  strings.Replace(canonical, "f", "F", 1),
		"braced":           "{" + canonical + "}",
		"urn prefix":       "urn:uuid:" + canonical,
		"upper urn prefix": "URN:UUID:" + canonical,
		"undashed":         strings.ReplaceAll(canonical, "-", ""),
		"padded":           " " + canonical,
		"empty":            "",
	} {
		t.Run(name, func(t *testing.T) {
			id, err := parse(raw)
			var he *echo.HTTPError
			if !errors.As(err, &he) {
				t.Fatalf("pathUUID(%q) = (%v, %v), want the malformed-id rejection", raw, id, err)
			}
			// Indistinguishable from a malformed id: a different answer would
			// tell a caller which strings the parser would have understood.
			if he.Code != ref.Code || he.Message != ref.Message {
				t.Errorf("pathUUID(%q) rejection = %d %q, want %d %q", raw, he.Code, he.Message, ref.Code, ref.Message)
			}
			if id != uuid.Nil {
				t.Errorf("pathUUID(%q) id = %v, want the nil UUID", raw, id)
			}
		})
	}
}

// TestMediaRouteRejectsAnAlternativeIDSpelling proves the rule reaches a
// cacheable media route: the canonical URL serves the playlist, and a second
// spelling of the same id is the 404 a malformed id gets — without the
// long-lived cache policy the route stamps on a real answer.
func TestMediaRouteRejectsAnAlternativeIDSpelling(t *testing.T) {
	srv, blobs, tcRepo, _ := videoServerEnv(t, testConfig())
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	id := createPublishedVideo(t, srv, tok, "ada", `{"title":"Clip","privacy":"public"}`)
	seedReadyHLS(t, tcRepo, blobs, id)
	version := hlsCacheVersion(tcRepo.playlists[uuid.MustParse(id)])
	upper := strings.ToUpper(id)
	if upper == id {
		t.Fatalf("fixture id %q has no hex letter to upper-case", id)
	}

	ok := getHLS(srv, "/api/v1/videos/"+id+"/hls/master.m3u8?v="+version, "")
	if ok.Code != http.StatusOK {
		t.Fatalf("canonical master = %d, want 200; body=%s", ok.Code, ok.Body.String())
	}

	// Every request carries its own request_id, so the two rejections are
	// compared on the fields a caller could tell them apart by.
	errorEnvelope := func(t *testing.T, rec *httptest.ResponseRecorder) [2]string {
		t.Helper()
		var body struct {
			Error struct{ Code, Message string } `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("error body %q: %v", rec.Body.String(), err)
		}
		return [2]string{body.Error.Code, body.Error.Message}
	}
	malformed := getHLS(srv, "/api/v1/videos/not-a-uuid/hls/master.m3u8?v="+version, "")
	for _, path := range []string{
		"/api/v1/videos/" + upper + "/hls/master.m3u8?v=" + version,
		"/api/v1/videos/" + upper + "/hls/240p/seg_00000.ts?v=" + version,
	} {
		rec := getHLS(srv, path, "")
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, rec.Code)
			continue
		}
		if got, want := errorEnvelope(t, rec), errorEnvelope(t, malformed); got != want {
			t.Errorf("GET %s error = %+v, want the malformed-id error %+v", path, got, want)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != malformed.Header().Get("Cache-Control") ||
			strings.Contains(cc, "public") || strings.Contains(cc, "immutable") {
			t.Errorf("GET %s Cache-Control = %q, want the malformed-id policy %q and nothing cacheable", path, cc, malformed.Header().Get("Cache-Control"))
		}
	}
}
