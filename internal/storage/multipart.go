package storage

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
)

var ErrMultipartIntegrity = errors.New("storage: invalid multipart metadata or checksum")

// MultipartPart describes a one-based S3 part. SHA256 is standard base64.
type MultipartPart struct {
	Number       int
	Size         int64
	ETag, SHA256 string
}

func (s *S3) core() minio.Core { return minio.Core{Client: s.client} }

func (s *S3) BeginMultipart(ctx context.Context, key string) (string, error) {
	if err := validateKey(key); err != nil {
		return "", err
	}
	id, err := s.core().NewMultipartUpload(ctx, s.bucket, key, minio.PutObjectOptions{
		UserMetadata: map[string]string{"x-amz-checksum-algorithm": "SHA256"},
	})
	if err == nil && id == "" {
		return "", ErrMultipartIntegrity
	}
	return id, classifyS3("begin-multipart", err)
}

func (p MultipartPart) digest() ([]byte, error) {
	raw, err := base64.StdEncoding.Strict().DecodeString(p.SHA256)
	if err != nil || len(raw) != sha256.Size || len(p.SHA256) != 44 ||
		p.Number < 1 || p.Number > 10000 || p.Size <= 0 || p.Size > 5<<30 {
		return nil, ErrMultipartIntegrity
	}
	return raw, nil
}

// SignPart binds the byte count (sent automatically for a Blob) and the digest
// to a single slot. A retry can only put the same bytes there.
func (s *S3) SignPart(ctx context.Context, key, id string, number int, size int64, checksum string, ttl time.Duration) (string, error) {
	if err := validateKey(key); err != nil {
		return "", err
	}
	part := MultipartPart{Number: number, Size: size, SHA256: checksum}
	if _, err := part.digest(); err != nil || id == "" {
		return "", ErrMultipartIntegrity
	}
	q := url.Values{"partNumber": {strconv.Itoa(number)}, "uploadId": {id}}
	h := http.Header{"Content-Length": {strconv.FormatInt(size, 10)}, "X-Amz-Checksum-Sha256": {checksum}}
	u, err := s.client.PresignHeader(ctx, http.MethodPut, s.bucket, key, ttl, q, h)
	if err != nil {
		return "", classifyS3("sign-part", err)
	}
	return u.String(), nil
}

func (s *S3) MultipartParts(ctx context.Context, key, id string) ([]MultipartPart, error) {
	if validateKey(key) != nil || id == "" {
		return nil, ErrInvalidKey
	}
	var parts []MultipartPart
	for marker := 0; ; {
		page, err := s.core().ListObjectParts(ctx, s.bucket, key, id, marker, 1000)
		if err != nil {
			if minio.ToErrorResponse(err).Code == minio.NoSuchUpload {
				return nil, ErrNotFound
			}
			return nil, classifyS3("list-parts", err)
		}
		prev := marker
		for _, p := range page.ObjectParts {
			part := MultipartPart{p.PartNumber, p.Size, p.ETag, p.ChecksumSHA256}
			if _, err := part.digest(); err != nil || part.Number <= prev || part.ETag == "" {
				return nil, ErrMultipartIntegrity
			}
			parts = append(parts, part)
			prev = part.Number
		}
		if !page.IsTruncated {
			return parts, nil
		}
		if prev == marker || page.NextPartNumberMarker != prev {
			return nil, ErrMultipartIntegrity
		}
		marker = prev
	}
}

// MultipartChecksum is S3's SHA-256 of the binary part digests, suffixed with
// the part count. Persist it before completion in case the response is lost.
func MultipartChecksum(parts []MultipartPart) (string, error) {
	h := sha256.New()
	if len(parts) == 0 {
		return "", ErrMultipartIntegrity
	}
	for i, p := range parts {
		raw, err := p.digest()
		if err != nil || p.Number != i+1 || p.ETag == "" {
			return "", ErrMultipartIntegrity
		}
		h.Write(raw)
	}
	return base64.StdEncoding.EncodeToString(h.Sum(nil)) + "-" + strconv.Itoa(len(parts)), nil
}

func (s *S3) FinishMultipart(ctx context.Context, key, id string, parts []MultipartPart) error {
	if err := validateKey(key); err != nil {
		return err
	}
	sum, err := MultipartChecksum(parts)
	if err != nil || id == "" {
		return ErrMultipartIntegrity
	}
	manifest := make([]minio.CompletePart, len(parts))
	for i, p := range parts {
		manifest[i] = minio.CompletePart{PartNumber: p.Number, ETag: p.ETag, ChecksumSHA256: p.SHA256}
	}
	info, err := s.core().CompleteMultipartUpload(ctx, s.bucket, key, id, manifest, minio.PutObjectOptions{
		UserMetadata: map[string]string{"x-amz-checksum-sha256": strings.SplitN(sum, "-", 2)[0], "x-amz-checksum-type": "COMPOSITE"},
	})
	if err != nil {
		return classifyS3("complete-multipart", err)
	}
	if info.ChecksumSHA256 != sum || info.ETag == "" {
		return errors.Join(ErrMultipartIntegrity, s.Delete(ctx, key))
	}
	return nil
}

func (s *S3) VerifyMultipart(ctx context.Context, key string, size int64, checksum string) error {
	if err := validateKey(key); err != nil {
		return err
	}
	info, err := s.client.StatObject(ctx, s.bucket, key, minio.StatObjectOptions{Checksum: true})
	if err != nil {
		return classifyS3("verify-multipart", err)
	}
	if size <= 0 || info.Size != size || checksum == "" || info.ChecksumSHA256 != checksum {
		return ErrMultipartIntegrity
	}
	return nil
}

func (s *S3) AbortMultipart(ctx context.Context, key, id string) error {
	if validateKey(key) != nil || id == "" {
		return ErrInvalidKey
	}
	err := s.core().AbortMultipartUpload(ctx, s.bucket, key, id)
	if err != nil && minio.ToErrorResponse(err).Code == minio.NoSuchUpload {
		return nil
	}
	return classifyS3("abort-multipart", err)
}
