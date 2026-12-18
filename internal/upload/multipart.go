package upload

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"time"

	"github.com/google/uuid"
	"github.com/vidra/vidra-core/internal/storage"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

var ErrChecksum = errors.New("upload: invalid part checksum")

type multipartRepo interface {
	BindMultipartUpload(context.Context, sqlcgen.BindMultipartUploadParams) (int64, error)
	SaveMultipartChecksum(context.Context, sqlcgen.SaveMultipartChecksumParams) (int64, error)
}
type multipartStoreAPI interface {
	BeginMultipart(context.Context, string) (string, error)
	SignPart(context.Context, string, string, int, int64, string, time.Duration) (string, error)
	MultipartParts(context.Context, string, string) ([]storage.MultipartPart, error)
	FinishMultipart(context.Context, string, string, []storage.MultipartPart) error
	VerifyMultipart(context.Context, string, int64, string) error
	AbortMultipart(context.Context, string, string) error
}

func multipartKey(id uuid.UUID) string { return chunkPrefix(id) + "/multipart" }

// StartMultipart is called only on a newly created session. Until the binding
// commits, no URL can be issued and the regular chunk path remains usable.
func (s *Service) StartMultipart(ctx context.Context, sess sqlcgen.UploadSession) (bool, error) {
	b, ok := s.blobs.(multipartStoreAPI)
	repo, dbOK := s.repo.(multipartRepo)
	if !ok || !dbOK || totalChunks(sess.TotalSize, sess.ChunkSize) > 10000 {
		return false, nil
	}
	key := multipartKey(sess.ID)
	id, err := b.BeginMultipart(ctx, key)
	if err != nil {
		// Fall back only while the client can still learn the session ID.
		return false, ctx.Err()
	}
	n, err := repo.BindMultipartUpload(ctx, sqlcgen.BindMultipartUploadParams{ID: sess.ID, S3UploadID: id})
	if err != nil || n != 1 {
		// If the request timed out, the sweeper might never learn this ID.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = b.AbortMultipart(cleanup, key, id)
		if err == nil {
			err = ErrNotActive
		}
		return false, err
	}
	return true, nil
}

// SessionFor checks ownership without listing parts on each signed request.
func (s *Service) SessionFor(ctx context.Context, id, user uuid.UUID) (sqlcgen.UploadSession, error) {
	return s.session(ctx, id, user)
}
func (s *Service) SignPart(ctx context.Context, id, user uuid.UUID, index int, sum string) (string, error) {
	sess, err := s.session(ctx, id, user)
	if err != nil {
		return "", err
	}
	ttl := min(sess.ExpiresAt.Sub(s.now()), 15*time.Minute)
	if sess.State != StateActive || sess.S3UploadID == "" || ttl < time.Second {
		return "", ErrNotActive
	}
	size, ok := chunkExpectedSize(sess.TotalSize, sess.ChunkSize, index)
	if !ok {
		return "", ErrChunkRange
	}
	if digest, err := base64.StdEncoding.Strict().DecodeString(sum); len(sum) != 44 || err != nil || len(digest) != 32 {
		return "", ErrChecksum
	}
	b, ok := s.blobs.(multipartStoreAPI)
	if !ok {
		return "", ErrStorageUnavailable
	}
	return b.SignPart(ctx, multipartKey(id), sess.S3UploadID, index+1, size, sum, ttl)
}

func (s *Service) directStatus(ctx context.Context, sess sqlcgen.UploadSession) (Status, error) {
	st := Status{Session: sess, TotalChunks: int(totalChunks(sess.TotalSize, sess.ChunkSize))}
	if sess.State == StateActive {
		b, ok := s.blobs.(multipartStoreAPI)
		if !ok {
			return Status{}, ErrStorageUnavailable
		}
		parts, err := b.MultipartParts(ctx, multipartKey(sess.ID), sess.S3UploadID)
		if err != nil {
			return Status{}, err
		}
		for _, p := range parts {
			n, ok := chunkExpectedSize(sess.TotalSize, sess.ChunkSize, p.Number-1)
			if !ok || n != p.Size {
				return Status{}, ErrChunkSize
			}
			st.BytesReceived += n
			st.ReceivedChunks = append(st.ReceivedChunks, p.Number-1)
		}
	} else if sess.State != StateCancelled {
		// A queued session has already passed the complete-parts check. The S3
		// transaction can disappear before the worker marks this session complete.
		st.BytesReceived = sess.TotalSize
		for i := range st.TotalChunks {
			st.ReceivedChunks = append(st.ReceivedChunks, i)
		}
	}
	return st, nil
}

func (s *Service) openMultipart(ctx context.Context, sess sqlcgen.UploadSession) (io.ReadCloser, error) {
	b, ok := s.blobs.(multipartStoreAPI)
	repo, dbOK := s.repo.(multipartRepo)
	if !ok || !dbOK {
		return nil, ErrStorageUnavailable
	}
	key, id := multipartKey(sess.ID), sess.S3UploadID
	parts, err := b.MultipartParts(ctx, key, id)
	switch {
	case errors.Is(err, storage.ErrNotFound) && sess.S3Checksum != "":
		// The previous worker may have lost the reply after S3 committed.
	case err != nil:
		return nil, err
	default:
		if int64(len(parts)) != totalChunks(sess.TotalSize, sess.ChunkSize) {
			return nil, ErrIncomplete
		}
		for i, p := range parts {
			expected, _ := chunkExpectedSize(sess.TotalSize, sess.ChunkSize, i)
			if p.Size != expected {
				return nil, ErrChunkSize
			}
		}
		sum, err := storage.MultipartChecksum(parts)
		if err != nil {
			return nil, err
		}
		n, err := repo.SaveMultipartChecksum(ctx, sqlcgen.SaveMultipartChecksumParams{ID: sess.ID, S3Checksum: sum})
		if err != nil {
			return nil, err
		}
		if n != 1 {
			return nil, ErrChecksum
		}
		sess.S3Checksum = sum
		if err = b.FinishMultipart(ctx, key, id, parts); err != nil {
			return nil, err
		}
	}
	if err = b.VerifyMultipart(ctx, key, sess.TotalSize, sess.S3Checksum); err != nil {
		return nil, err
	}
	return s.blobs.Open(ctx, key)
}
