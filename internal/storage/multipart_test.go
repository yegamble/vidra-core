package storage

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestS3MultipartVerification(t *testing.T) {
	const key = "uploads/session/multipart"
	sum := base64.StdEncoding.EncodeToString(make([]byte, 32))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch {
		case r.Method == "POST":
			fmt.Fprint(w, "<CompleteMultipartUploadResult><Bucket>vidra-media</Bucket><ETag>x</ETag><ChecksumSHA256>wrong</ChecksumSHA256></CompleteMultipartUploadResult>")
		case r.Method == "DELETE":
			w.WriteHeader(http.StatusNoContent)
		case q.Get("uploadId") == "bad":
			fmt.Fprint(w, "<ListPartsResult><Part><PartNumber>1</PartNumber><Size>1</Size><ETag>one</ETag></Part></ListPartsResult>")
		case q.Get("uploadId") == "truncated":
			fmt.Fprint(w, "<ListPartsResult><IsTruncated>true</IsTruncated></ListPartsResult>")
		default:
			n := map[string]int{"0": 1, "1": 2}[q.Get("part-number-marker")]
			fmt.Fprintf(w, "<ListPartsResult><IsTruncated>%t</IsTruncated><NextPartNumberMarker>%d</NextPartNumberMarker>"+
				"<Part><PartNumber>%d</PartNumber><Size>8388608</Size><ETag>etag%d</ETag><ChecksumSHA256>%s</ChecksumSHA256></Part></ListPartsResult>", n == 1, n, n, n, sum)
		}
	}))
	defer srv.Close()
	cfg := validS3Config()
	cfg.Endpoint, cfg.Region = strings.TrimPrefix(srv.URL, "http://"), "us-east-1"
	s, err := NewS3(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	parts, err := s.MultipartParts(ctx, key, "valid")
	if err != nil || len(parts) != 2 || parts[1] != (MultipartPart{2, 8 << 20, "etag2", sum}) {
		t.Fatalf("paginated parts: %v %v", parts, err)
	}
	if !errors.Is(s.FinishMultipart(ctx, key, "valid", parts), ErrMultipartIntegrity) {
		t.Fatal("accepted wrong checksum")
	}
	for _, id := range []string{"bad", "truncated"} {
		if _, err := s.MultipartParts(ctx, key, id); !errors.Is(err, ErrMultipartIntegrity) {
			t.Fatalf("invalid parts %s: %v", id, err)
		}
	}
	if _, err := s.SignPart(ctx, key, "bad", 1, 10, "YQ==", time.Minute); err == nil {
		t.Fatal("signed invalid checksum")
	}
}
