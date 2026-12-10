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
