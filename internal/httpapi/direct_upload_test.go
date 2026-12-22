package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/vidra/vidra-core/internal/storage"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
	"github.com/vidra/vidra-core/internal/upload"
)

type signingRepo struct{ *uploadFakeRepo }

func (r signingRepo) BindMultipartUpload(_ context.Context, p sqlcgen.BindMultipartUploadParams) (int64, error) {
	s := r.sessions[p.ID]
	s.S3UploadID = p.S3UploadID
	r.sessions[p.ID] = s
	return 1, nil
}

func (signingRepo) SaveMultipartChecksum(context.Context, sqlcgen.SaveMultipartChecksumParams) (int64, error) {
	panic("unexpected completion")
}

type signingStore struct{ *storage.S3 }

func (signingStore) BeginMultipart(context.Context, string) (string, error) {
	return "multipart-id", nil
}

func (signingStore) MultipartParts(context.Context, string, string) ([]storage.MultipartPart, error) {
	return nil, nil
}

func (signingStore) SignPart(context.Context, string, string, int, int64, string, time.Duration) (string, error) {
	return "https://example.test/part", nil
}

func TestDirectUploadSigning(t *testing.T) {
	cfg := testConfig()
	cfg.UploadMaxSize = "64M"
	srv := videoServerCfg(t, cfg)
	owner := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	editor, editorID := inviteEditor(t, srv, owner, "ada", "bob", "bob@example.test")
	id := createVideo(t, srv, owner, "ada", `{"title":"test"}`)
	open := func(path string, direct bool) string {
		t.Helper()
		rec := sendJSONAuth(srv, http.MethodPost, path, `{"filename":"clip.mp4","size":9000000,"direct_upload":true}`, editor)
		var session uploadSessionResponse
		if rec.Code != 201 || json.Unmarshal(rec.Body.Bytes(), &session) != nil || session.DirectUpload != direct {
			t.Fatalf("session HTTP %d, expected direct_upload=%t", rec.Code, direct)
		}
		return "/api/v1/uploads/" + session.UploadID
	}
	path := "/api/v1/videos/" + id + "/upload-session"
	srv.cfg.StorageS3DirectUploads = true
	open(path, false) // local storage
	srv.uploadsvc = upload.NewService(signingRepo{newUploadFakeRepo()}, signingStore{})
	srv.cfg.StorageS3DirectUploads = false
	open(path, false)
	srv.cfg.StorageS3DirectUploads = true
	srv.cfg.Environment, srv.cfg.StorageS3UseSSL = "production", false
	open(path, false) // A private HTTP endpoint cannot accept browser PUTs in production.
	srv.cfg.StorageS3UseSSL = true
	if session := openUploadSession(t, srv, id, "legacy.mp4", 9000000, owner); session.DirectUpload {
		t.Fatal("client did not opt in")
	}
	base := open(path, true)
	rec := sendJSONAuth(srv, http.MethodGet, base, "", editor)
	var status uploadStatusResponse
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &status) != nil || !status.DirectUpload {
		t.Fatal("resume lost the negotiated transport")
	}
	const digest = `{"sha256":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}`
	srv.cfg.StorageS3DirectUploads = false
	if postJSONAuth(srv, base+"/parts/0/sign", digest, editor).Code != 403 {
		t.Error("direct uploads disabled but signing still allowed")
	}
	srv.cfg.StorageS3DirectUploads = true
	for _, tc := range []struct {
		token, index, body string
		want               int
	}{
		{owner, "0", digest, 404}, {editor, "x", digest, 400}, {editor, "2", digest, 422},
		{editor, "1", `{"sha256":"bad"}`, 422}, {editor, "1", digest, 200},
	} {
		rec := sendJSONAuth(srv, http.MethodPost, base+"/parts/"+tc.index+"/sign", tc.body, tc.token)
		if rec.Code != tc.want {
			t.Errorf("sign %s = %d, want %d", tc.index, rec.Code, tc.want)
		}
		if tc.want == 200 {
			var result struct {
				URL string `json:"url"`
			}
			if rec.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(rec.Body.Bytes(), &result) != nil || result.URL != "https://example.test/part" {
				t.Error("missing signed URL or no-store")
			}
		}
	}
	patchSettings(t, srv, owner, `{"video_replace_enabled":true}`)
	published := publishVideoWithFile(t, srv, owner, "ada", "Clip", "v0 bytes")
	replacement := open("/api/v1/videos/"+published+"/replace-session", true)
	if sendJSONAuth(srv, http.MethodDelete, "/api/v1/channels/ada/members/"+editorID, "", owner).Code != 204 {
		t.Fatal("editor removal failed")
	}
	for _, session := range []string{base, replacement} {
		if postJSONAuth(srv, session+"/parts/0/sign", digest, editor).Code != 404 {
			t.Error("removed editor could still request a signature")
		}
	}
}
