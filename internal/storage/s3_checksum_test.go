package storage

import (
	"context"
	"crypto/md5"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A bucket with default Object Lock retention can reject even a plain PUT
// without an explicit checksum. Check the SDK's actual request, not its options.
func TestS3ObjectLockChecksum(t *testing.T) {
	const payload = "media bytes"
	sum := md5.Sum([]byte(payload))
	want := base64.StdEncoding.EncodeToString(sum[:])
	for _, tc := range []struct {
		name string
		body io.Reader
		size int64
	}{
		{"seekable", strings.NewReader(payload), int64(len(payload))},
		{"nonseekable", io.LimitReader(strings.NewReader(payload), int64(len(payload))), int64(len(payload))},
		{"streaming", strings.NewReader(payload), SizeUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				switch {
				case r.Method == http.MethodPost && r.URL.Query().Has("uploads"):
					_, _ = io.WriteString(w, "<InitiateMultipartUploadResult><UploadId>test</UploadId></InitiateMultipartUploadResult>")
				case r.Method == http.MethodPut:
					if got := r.Header.Get("Content-MD5"); got != want {
						t.Errorf("Content-MD5 = %q, want %q", got, want)
						http.Error(w, "<Error><Code>InvalidRequest</Code><Message>checksum required</Message></Error>", http.StatusBadRequest)
						return
					}
					w.Header().Set("ETag", `"test-etag"`)
				case r.Method == http.MethodPost && r.URL.Query().Get("uploadId") == "test":
					_, _ = io.WriteString(w, "<CompleteMultipartUploadResult><Bucket>vidra-media</Bucket><Key>media.mp4</Key><ETag>test-etag</ETag></CompleteMultipartUploadResult>")
				case r.Method == http.MethodDelete: // Abort after a failed part.
					w.WriteHeader(http.StatusNoContent)
				default:
					http.Error(w, "unexpected request", http.StatusBadRequest)
				}
			}))
			defer server.Close()
			cfg := validS3Config()
			cfg.Endpoint, cfg.Region = strings.TrimPrefix(server.URL, "http://"), "us-east-1"
			store, err := NewS3(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if n, err := store.PutSized(context.Background(), "media.mp4", tc.body, tc.size); err != nil || n != int64(len(payload)) {
				t.Fatalf("PutSized = %d, %v", n, err)
			}
		})
	}
}
