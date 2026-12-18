//go:build integration

package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/vidra/vidra-core/internal/storage"
	"github.com/vidra/vidra-core/internal/upload"
)

// Model the worker losing its connection after S3 has consumed the upload ID.
type lostCompletion struct{ *storage.S3 }

func (s lostCompletion) FinishMultipart(ctx context.Context, key, id string, parts []storage.MultipartPart) error {
	if err := s.S3.FinishMultipart(ctx, key, id, parts); err != nil {
		return err
	}
	return io.ErrUnexpectedEOF
}

func TestDirectUploadLostCompletion(t *testing.T) {
	endpoint := os.Getenv("S3_TEST_ENDPOINT")
	if endpoint == "" {
		t.Skip("S3_TEST_ENDPOINT not set")
	}
	ctx := t.Context()
	st, err := New(ctx, dsn(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	video, cleanup := seedVideoRow(t, st)
	defer cleanup()
	var channel, owner uuid.UUID
	err = st.Pool.QueryRow(ctx, "SELECT c.id, c.owner_id FROM channels c JOIN videos v ON v.channel_id=c.id WHERE v.id=$1", video).Scan(&channel, &owner)
	if err != nil {
		t.Fatal(err)
	}
	value := func(key, fallback string) string {
		if v := os.Getenv(key); v != "" {
			return v
		}
		return fallback
	}
	b, err := storage.NewS3(storage.S3Config{
		Endpoint: endpoint, Bucket: value("S3_TEST_BUCKET", "vidra-test"),
		AccessKey: value("S3_TEST_ACCESS_KEY", "vidra"), SecretKey: value("S3_TEST_SECRET_KEY", "vidra-dev-secret"),
		UseSSL: os.Getenv("S3_TEST_USE_SSL") == "true", ForcePathStyle: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.EnsureBucket(ctx); err != nil {
		t.Fatal(err)
	}
	s := upload.NewService(st.Queries(), lostCompletion{b})
	original := append(bytes.Repeat([]byte("01234567"), 1<<20), "short tail"...)
	sess, err := s.CreateSession(ctx, video, channel, owner, "clip.mp4", int64(len(original)), "", upload.PurposeUpload)
	if err != nil {
		t.Fatal(err)
	}
	id := sess.ID
	if ok, err := s.StartMultipart(ctx, sess); !ok || err != nil {
		t.Fatal("initiate", err)
	}
	defer func() {
		if t.Failed() {
			_ = s.MarkFailed(ctx, id, "test cleanup")
		}
	}()
	for _, index := range []int{1, 0} {
		start := index * int(sess.ChunkSize)
		part := original[start:min(start+int(sess.ChunkSize), len(original))]
		digest := sha256.Sum256(part)
		sum := base64.StdEncoding.EncodeToString(digest[:])
		url, err := s.SignPart(ctx, id, owner, index, sum)
		if err != nil {
			t.Fatal("sign part", index)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, bytes.NewReader(part))
		if err != nil {
			t.Fatal("invalid URL")
		}
		req.Header.Set("X-Amz-Checksum-Sha256", sum)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal("sending part", index)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusOK || res.Header.Get("X-Amz-Checksum-Sha256") != sum {
			t.Fatalf("unverified storage response for part %d, status %d", index, res.StatusCode)
		}
		if index == 1 {
			status, err := s.StatusFor(ctx, id, owner)
			if err != nil || len(status.ReceivedChunks) != 1 || status.ReceivedChunks[0] != index || status.BytesReceived != int64(len(part)) {
				t.Fatal("out of order resume", err)
			}
		}
	}
	if _, err := s.ValidateComplete(ctx, id, owner); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.MarkQueued(ctx, id); !ok || err != nil {
		t.Fatal("queue", err)
	}
	if err := s.MarkProcessing(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Assemble(ctx, id); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal("lost reply", err)
	}
	// Use a fresh service. Only the database and bucket survive a restart.
	restarted := upload.NewService(st.Queries(), b)
	_, reader, err := restarted.Assemble(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(reader)
	reader.Close()
	if err != nil || !bytes.Equal(got, original) {
		t.Fatal("recovered source did not match", err)
	}
	if err := restarted.MarkCompleted(ctx, id); err != nil {
		t.Fatal(err)
	}
	if exists, err := b.Exists(ctx, "uploads/"+id.String()+"/multipart"); err != nil || exists {
		t.Fatal("staged object survived completion", err)
	}
}
