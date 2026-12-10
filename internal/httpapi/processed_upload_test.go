package httpapi

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/vidra/vidra-core/internal/instancesettings"
	"github.com/vidra/vidra-core/internal/processedupload"
)

func TestProcessedUploadSessionAtTwentyGiBBoundary(t *testing.T) {
	cfg := quotaCfg(0)
	cfg.UploadMaxSize = "21474836480"
	cfg.UploadNormalizerSocket = "/run/processor.sock"
	srv := videoServerCfg(t, cfg)
	token := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	id := createVideo(t, srv, token, "ada", `{"title":"large"}`)
	session := openUploadSession(t, srv, id, "large.mp4", int(processedupload.MaxInputBytes), token)
	if session.TotalChunks != int(processedupload.MaxInputBytes)/session.ChunkSize {
		t.Fatalf("unexpected chunk geometry: %+v", session)
	}
	rec := sendJSONAuth(srv, http.MethodPost, "/api/v1/videos/"+id+"/upload-session", `{"filename":"large.mp4","size":21474836481}`, token)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("one byte over: HTTP %d, %s", rec.Code, rec.Body.String())
	}
	if got := srv.uploadMaxSizeBytes(); got != processedupload.MaxScannedBytes {
		t.Fatalf("raw upload allowed %d bytes", got)
	}
	if got := cfg.UploadLimit(1024, true); got != 1024 {
		t.Fatalf("overrode operator cap: %d", got)
	}
	cfg.UploadNormalizerSocket, cfg.ClamAVAddr, cfg.MalwareScanMode = "", "clamav:3310", "fail-closed"
	cfg.MalwareScanEnabled = true
	rec = sendJSONAuth(srv, http.MethodPost, "/api/v1/videos/"+id+"/upload-session", `{"filename":"large.mp4","size":21474836480}`, token)
	if rec.Code != http.StatusRequestEntityTooLarge || srv.uploadMaxSizeBytes() != processedupload.MaxScannedBytes {
		t.Fatalf("broker-off instance accepted oversized raw media: HTTP %d, direct cap %d", rec.Code, srv.uploadMaxSizeBytes())
	}
}

// TestUploadCapReportsEnforcedValue pins the admin read side of the scan-limit
// clamp. An operator who sets upload_max_size_bytes to 0 ("no cap") on a
// fail-closed scanning instance used to be shown "unlimited" by both admin
// reads while every upload past the whole-file scan limit was refused 413 —
// indistinguishable from a setting that had not applied.
func TestUploadCapReportsEnforcedValue(t *testing.T) {
	cfg := quotaCfg(0)
	cfg.MalwareScanEnabled, cfg.ClamAVAddr, cfg.MalwareScanMode = true, "clamav:3310", "fail-closed"
	srv := videoServerCfg(t, cfg)
	token := createChannelFor(t, srv, "ada", "ada@example.test", "ada")

	// A configured cap below the scan limit is enforced as written: nothing to report.
	setInt(t, srv, token, instancesettings.KeyUploadMaxSizeBytes, 3<<20)
	if v := settingView(t, instanceSettings(t, srv, token), instancesettings.KeyUploadMaxSizeBytes); v.Enforced != nil {
		t.Fatalf("cap under the scan limit reported an enforced override: %+v", v.Enforced)
	}

	setInt(t, srv, token, instancesettings.KeyUploadMaxSizeBytes, 0)
	v := settingView(t, instanceSettings(t, srv, token), instancesettings.KeyUploadMaxSizeBytes)
	if v.Enforced == nil || v.Enforced.Value != processedupload.MaxScannedBytes || v.Enforced.Reason != enforcedReasonScanLimit {
		t.Fatalf("no-cap setting on a fail-closed instance: enforced = %+v, want %d (%s)", v.Enforced, processedupload.MaxScannedBytes, enforcedReasonScanLimit)
	}
	var infra infrastructureResponse
	if err := json.Unmarshal(getWithAuth(srv, "/api/v1/admin/infrastructure", token).Body.Bytes(), &infra); err != nil {
		t.Fatalf("decode infrastructure: %v", err)
	}
	if infra.Server.UploadMaxBytes != processedupload.MaxScannedBytes {
		t.Fatalf("infrastructure upload_max_bytes = %d, want the enforced %d", infra.Server.UploadMaxBytes, processedupload.MaxScannedBytes)
	}

	// With the local processor installed the resumable path admits the larger
	// reconstructed-input limit, and that is the number to show.
	cfg.UploadNormalizerSocket = "/run/processor.sock"
	v = settingView(t, instanceSettings(t, srv, token), instancesettings.KeyUploadMaxSizeBytes)
	if v.Enforced == nil || v.Enforced.Value != processedupload.MaxInputBytes || v.Enforced.Reason != enforcedReasonProcessedUploadLimit {
		t.Fatalf("no-cap setting with the processor: enforced = %+v, want %d (%s)", v.Enforced, processedupload.MaxInputBytes, enforcedReasonProcessedUploadLimit)
	}
}

// TestEnforcedUploadMaxSizeAcrossDeployShapes walks every (scanner, processor,
// configured) shape. The report must be present exactly when the resumable
// route's cap differs from the configured one — a rule keyed on "configured is
// 0" alone would miss a finite cap above the limit — and the infrastructure
// read must carry the same enforced figure in every shape.
func TestEnforcedUploadMaxSizeAcrossDeployShapes(t *testing.T) {
	const scanned, input = processedupload.MaxScannedBytes, processedupload.MaxInputBytes
	cfg := quotaCfg(0)
	srv := videoServerCfg(t, cfg)
	token := createChannelFor(t, srv, "ada", "ada@example.test", "ada")

	cases := []struct {
		name       string
		mode       string // "" = scanner off
		socket     bool
		configured int64
		want       int64 // enforced value; 0 = enforced as written
		reason     string
	}{
		{"scanner off, no cap", "", false, 0, 0, ""},
		{"scanner off, large cap", "", false, 5 << 30, 0, ""},
		{"fail-open, no cap", "fail-open", false, 0, 0, ""},
		{"fail-closed, under the limit", "fail-closed", false, 3 << 20, 0, ""},
		{"fail-closed, exactly the limit", "fail-closed", false, scanned, 0, ""},
		{"fail-closed, no cap", "fail-closed", false, 0, scanned, enforcedReasonScanLimit},
		{"fail-closed, 2 GiB", "fail-closed", false, 2 << 30, scanned, enforcedReasonScanLimit},
		{"fail-closed, over the limit", "fail-closed", false, 5 << 30, scanned, enforcedReasonScanLimit},
		{"processor, under the scan limit", "fail-closed", true, 3 << 20, 0, ""},
		{"processor, between the limits", "fail-closed", true, 5 << 30, 0, ""},
		{"processor, exactly the limit", "fail-closed", true, input, 0, ""},
		{"processor, no cap", "fail-closed", true, 0, input, enforcedReasonProcessedUploadLimit},
		{"processor, over the limit", "fail-closed", true, 30 << 30, input, enforcedReasonProcessedUploadLimit},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg.MalwareScanEnabled, cfg.ClamAVAddr, cfg.MalwareScanMode = tc.mode != "", "", tc.mode
			if tc.mode != "" {
				cfg.ClamAVAddr = "clamav:3310"
			}
			cfg.UploadNormalizerSocket = ""
			if tc.socket {
				cfg.UploadNormalizerSocket = "/run/processor.sock"
			}
			setInt(t, srv, token, instancesettings.KeyUploadMaxSizeBytes, tc.configured)

			wantCap := tc.configured
			if tc.want != 0 {
				wantCap = tc.want
			}
			// The figure reported is the one the resumable route applies.
			if got := cfg.UploadLimit(tc.configured, true); got != wantCap {
				t.Fatalf("UploadLimit(%d, resumable) = %d, want %d", tc.configured, got, wantCap)
			}
			v := settingView(t, instanceSettings(t, srv, token), instancesettings.KeyUploadMaxSizeBytes)
			switch {
			case tc.want == 0 && v.Enforced != nil:
				t.Fatalf("cap enforced as written reported an override: %+v", v.Enforced)
			case tc.want != 0 && (v.Enforced == nil || v.Enforced.Value != tc.want || v.Enforced.Reason != tc.reason):
				t.Fatalf("enforced = %+v, want %d (%s)", v.Enforced, tc.want, tc.reason)
			}
			var infra infrastructureResponse
			if err := json.Unmarshal(getWithAuth(srv, "/api/v1/admin/infrastructure", token).Body.Bytes(), &infra); err != nil {
				t.Fatalf("decode infrastructure: %v", err)
			}
			if infra.Server.UploadMaxBytes != wantCap {
				t.Fatalf("infrastructure upload_max_bytes = %d, want %d", infra.Server.UploadMaxBytes, wantCap)
			}
		})
	}
}
