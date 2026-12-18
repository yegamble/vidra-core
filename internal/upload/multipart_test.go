package upload

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/vidra/vidra-core/internal/storage"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

type directRepo struct{ *fakeRepo }

func (r directRepo) BindMultipartUpload(_ context.Context, p sqlcgen.BindMultipartUploadParams) (int64, error) {
	s := r.sessions[p.ID]
	s.S3UploadID = p.S3UploadID
	r.sessions[p.ID] = s
	return 1, nil
}
func (r directRepo) SaveMultipartChecksum(_ context.Context, p sqlcgen.SaveMultipartChecksumParams) (int64, error) {
	s := r.sessions[p.ID]
	if s.S3Checksum != "" && s.S3Checksum != p.S3Checksum {
		return 0, nil
	}
	s.S3Checksum = p.S3Checksum
	r.sessions[p.ID] = s
	return 1, nil
}

type multipartStore struct {
	*storage.S3
	parts   []storage.MultipartPart
	aborted bool
	sum     string
}

func (*multipartStore) BeginMultipart(context.Context, string) (string, error) { return "opaque", nil }
func (m *multipartStore) MultipartParts(context.Context, string, string) ([]storage.MultipartPart, error) {
	if m.sum != "" {
		return nil, storage.ErrNotFound
	}
	return m.parts, nil
}
func (m *multipartStore) FinishMultipart(_ context.Context, _, _ string, p []storage.MultipartPart) error {
	m.sum, _ = storage.MultipartChecksum(p)
	return io.ErrUnexpectedEOF
}
func (m *multipartStore) VerifyMultipart(_ context.Context, _ string, size int64, sum string) error {
	if size != 6 || sum != m.sum {
		return storage.ErrMultipartIntegrity
	}
	return nil
}
func (m *multipartStore) Open(context.Context, string) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("abcdef")), nil
}
func (m *multipartStore) DeletePrefix(context.Context, string) error { return nil }
func (m *multipartStore) AbortMultipart(context.Context, string, string) error {
	m.aborted = true
	return nil
}

type timeoutStore struct {
	*multipartStore
	beginError error
}

func (m timeoutStore) BeginMultipart(context.Context, string) (string, error) {
	return "opaque", m.beginError
}

func (m timeoutStore) AbortMultipart(ctx context.Context, _, _ string) error {
	_, bounded := ctx.Deadline()
	m.aborted = ctx.Err() == nil && bounded
	return ctx.Err()
}

type timedOutRepo struct{ directRepo }

func (timedOutRepo) BindMultipartUpload(ctx context.Context, _ sqlcgen.BindMultipartUploadParams) (int64, error) {
	return 0, ctx.Err()
}

func TestMultipartSetupTimeout(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, err := range []error{context.Canceled, nil} {
		store := timeoutStore{&multipartStore{}, err}
		svc := NewService(timedOutRepo{}, store)
		sess := sqlcgen.UploadSession{ID: uuid.New(), TotalSize: 8, ChunkSize: 4}
		if ok, got := svc.StartMultipart(ctx, sess); ok || !errors.Is(got, context.Canceled) {
			t.Error("cancelled setup must release the session", got)
		}
		if store.aborted != (err == nil) {
			t.Error("abort only a successful initiation, with its own deadline")
		}
	}
}

func TestMultipartRecovery(t *testing.T) {
	ctx := t.Context()
	user := uuid.New()
	m := &multipartStore{}
	r := directRepo{newFakeRepo()}
	svc := NewService(r, m, WithChunkSize(4))
	session, err := svc.CreateSession(ctx, uuid.New(), uuid.New(), user, "clip.mp4", 6, "", PurposeUpload)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := svc.StartMultipart(ctx, session); !ok || err != nil {
		t.Fatal("start", err)
	}
	id := session.ID
	checksum := strings.Repeat("A", 43) + "="
	if _, err = svc.PutChunk(ctx, id, user, 0, nil); !errors.Is(err, ErrNotActive) {
		t.Fatal("mixed transports", err)
	}
	m.parts = []storage.MultipartPart{{Number: 2, Size: 2, ETag: "two", SHA256: checksum}}
	st, err := svc.StatusFor(ctx, id, user)
	if err != nil || st.BytesReceived != 2 || st.ReceivedChunks[0] != 1 {
		t.Fatal("resume", err)
	}
	if _, err = svc.ValidateComplete(ctx, id, user); !errors.Is(err, ErrIncomplete) {
		t.Fatal("missing part", err)
	}
	m.parts = append([]storage.MultipartPart{{Number: 1, Size: 4, ETag: "one", SHA256: checksum}}, m.parts...)
	if _, err = svc.ValidateComplete(ctx, id, user); err != nil {
		t.Fatal(err)
	}
	if _, err = svc.MarkQueued(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, _, err = svc.Assemble(ctx, id); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal("lost reply", err)
	}
	_, reader, err := svc.Assemble(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	reader.Close()
	m.sum = "changed"
	if _, _, err = svc.Assemble(ctx, id); !errors.Is(err, storage.ErrMultipartIntegrity) {
		t.Fatal("corrupted object", err)
	}
	if err := svc.MarkFailed(ctx, id, "checksum mismatch"); err != nil || !m.aborted {
		t.Fatal("terminal cleanup", err)
	}
}
