package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/instancesettings"
)

// getInstanceIPFSPlayback fetches GET /instance and returns its raw
// ipfs_playback object, failing if the block is missing.
func getInstanceIPFSPlayback(t *testing.T, srv *Server) map[string]json.RawMessage {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/instance", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /instance = %d; body=%s", rec.Code, rec.Body.String())
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("decode instance: %v", err)
	}
	raw, ok := doc["ipfs_playback"]
	if !ok {
		t.Fatalf("GET /instance has no ipfs_playback block; body=%s", rec.Body.String())
	}
	var block map[string]json.RawMessage
	if err := json.Unmarshal(raw, &block); err != nil {
		t.Fatalf("decode ipfs_playback: %v; raw=%s", err, raw)
	}
	return block
}

// TestInstanceIPFSPlayback: the public document tells the player whether the
// admin made verified IPFS playback the default, whether this core enrols
// public videos on the reference node (creator disclosure), and the hold-back.
// The endpoint is public and cached, so the block carries exactly those three
// fields: no counts, CIDs or node details.
func TestInstanceIPFSPlayback(t *testing.T) {
	cases := []struct {
		name        string
		flag        bool
		settings    map[string]instancesettings.Update // nil: no settings service wired
		wantDefault string
		wantEnrol   string
		wantDays    string
	}{
		{name: "defaults, no settings service", wantDefault: "false", wantEnrol: "false", wantDays: "7"},
		{name: "defaults, settings service", settings: map[string]instancesettings.Update{}, wantDefault: "false", wantEnrol: "false", wantDays: "7"},
		{
			// The admin default means nothing while the feature is off: no
			// session offers ipfs_verified, so a player told to default to it
			// would have nothing to play.
			name: "admin default on, flag off", settings: map[string]instancesettings.Update{
				instancesettings.KeyPlayerIPFSVerifiedDefault: {Value: instancesettings.FormatBool(true)},
				instancesettings.KeyIPFSReferenceHoldbackDays: {Value: "3"},
			},
			wantDefault: "false", wantEnrol: "false", wantDays: "3",
		},
		{name: "flag on, admin default off", flag: true, settings: map[string]instancesettings.Update{}, wantDefault: "false", wantEnrol: "true", wantDays: "7"},
		{
			name: "flag on, admin overrides", flag: true, settings: map[string]instancesettings.Update{
				instancesettings.KeyPlayerIPFSVerifiedDefault: {Value: instancesettings.FormatBool(true)},
				instancesettings.KeyIPFSReferenceHoldbackDays: {Value: "0"},
			},
			wantDefault: "true", wantEnrol: "true", wantDays: "0",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig()
			cfg.IPFSVerifiedPlayback = tc.flag
			var opts []Option
			if tc.settings != nil {
				svc := instancesettings.NewService(newInstanceSettingsFakeRepo(), settingsDefaultsFromConfig(cfg))
				if err := svc.Load(context.Background()); err != nil {
					t.Fatalf("settings load: %v", err)
				}
				if len(tc.settings) > 0 {
					if err := svc.Apply(context.Background(), tc.settings, uuid.New()); err != nil {
						t.Fatalf("apply: %v", err)
					}
				}
				opts = append(opts, WithSettingsService(svc))
			}
			block := getInstanceIPFSPlayback(t, New(cfg, nil, nil, opts...))
			if len(block) != 3 {
				t.Fatalf("ipfs_playback = %v; want exactly verified_default, reference_enrolment, holdback_days", block)
			}
			for key, want := range map[string]string{
				"verified_default":    tc.wantDefault,
				"reference_enrolment": tc.wantEnrol,
				"holdback_days":       tc.wantDays,
			} {
				if got := string(block[key]); got != want {
					t.Errorf("ipfs_playback.%s = %s, want %s", key, got, want)
				}
			}
		})
	}
}

// TestInstanceIPFSPlaybackSchemaContract holds the ipfs_playback schema to the
// Go struct the same three ways as features and branding: the frontend's
// generated client is the only way vidra-user learns these fields exist.
func TestInstanceIPFSPlaybackSchemaContract(t *testing.T) {
	specPath := filepath.Join("..", "..", "api", "openapi.yaml")
	props, required := instanceObjectSchema(t, specPath, "ipfs_playback")
	assertObjectSchemaContract(t, "ipfs_playback", "instanceIPFSPlayback", props, required, jsonFieldNames(t, instanceIPFSPlayback{}))
}
