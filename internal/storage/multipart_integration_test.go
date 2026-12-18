//go:build integration

package storage

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestS3MultipartRoundTrip(t *testing.T) {
	s := newS3TestBackend(t)
	ctx := t.Context()
	key := testKey(t, s, "multipart")
	id, err := s.BeginMultipart(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	defer s.AbortMultipart(ctx, key, id)
	body := bytes.Repeat([]byte{1}, 8<<20)
	tail := []byte("tail")
	for i, data := range [][]byte{tail, body} {
		sum := sha256.Sum256(data)
		checksum := base64.StdEncoding.EncodeToString(sum[:])
		raw, err := s.SignPart(ctx, key, id, 2-i, int64(len(data)), checksum, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		put := func(b []byte, header string, code int) {
			req, err := http.NewRequestWithContext(ctx, http.MethodPut, raw, bytes.NewReader(b))
			if err != nil {
				t.Fatal("invalid URL")
			}
			req.Header.Set("X-Amz-Checksum-Sha256", header)
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal("part upload failed")
			}
			defer res.Body.Close()
			if res.StatusCode != code {
				t.Errorf("got %d, want %d", res.StatusCode, code)
			}
		}
		if i == 0 {
			put([]byte("fail"), checksum, 400)
			put(data[:3], checksum, 403)
			put(data, base64.StdEncoding.EncodeToString(make([]byte, 32)), 403)
		}
		put(data, checksum, 200)
	}
	parts, err := s.MultipartParts(ctx, key, id)
	if err != nil || len(parts) != 2 {
		t.Fatalf("parts: %v %v", parts, err)
	}
	sum, err := MultipartChecksum(parts)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FinishMultipart(ctx, key, id, parts); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MultipartParts(ctx, key, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after completion: %v", err)
	}
	if err := s.VerifyMultipart(ctx, key, int64(len(body)+len(tail)), sum); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(s.VerifyMultipart(ctx, key, int64(len(body)+len(tail)), sum+"0"), ErrMultipartIntegrity) {
		t.Fatal("accepted wrong checksum on recovery")
	}
}
