// Package objstore holds snapshots in an S3-compatible store. Only the
// service reaches it: sandbox pods never get its keys, a URL to it, or a
// route to it; the service moves every snapshot byte itself.
package objstore

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

type Store struct {
	api    *minio.Client
	bucket string
	prefix string
}

type Config struct {
	Endpoint  string
	Secure    bool
	Region    string
	Bucket    string
	Prefix    string
	AccessKey string
	SealedKey string
}

func New(c Config) (*Store, error) {
	api, err := minio.New(c.Endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(c.AccessKey, c.SealedKey, ""),
		Secure: c.Secure,
		Region: c.Region,
	})
	if err != nil {
		return nil, err
	}
	return &Store{api: api, bucket: c.Bucket, prefix: c.Prefix}, nil
}

// Check makes sure the bucket exists, creating it when the keys may.
func (s *Store) Check(ctx context.Context) error {
	ok, err := s.api.BucketExists(ctx, s.bucket)
	if err != nil {
		return fmt.Errorf("object store: %w", err)
	}
	if ok {
		return nil
	}
	if err := s.api.MakeBucket(ctx, s.bucket, minio.MakeBucketOptions{}); err != nil {
		return fmt.Errorf("object store: bucket %s is missing and cannot be created: %w", s.bucket, err)
	}
	return nil
}

// Key is the object key of a snapshot.
func (s *Store) Key(instance, sandbox, snapshot string) string {
	return s.prefix + instance + "/" + sandbox + "/" + snapshot + ".tar.zst"
}

// Put streams size bytes of r to key, in parts: it never holds the whole
// object in memory.
func (s *Store) Put(ctx context.Context, key string, r io.Reader, size int64) error {
	_, err := s.api.PutObject(ctx, s.bucket, key, r, size, minio.PutObjectOptions{
		ContentType: "application/zstd", PartSize: 16 << 20})
	return err
}

// Get opens key for reading, with its size, or ErrMissing.
func (s *Store) Get(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	o, err := s.api.GetObject(ctx, s.bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, 0, err
	}
	info, err := o.Stat()
	if err != nil {
		_ = o.Close()
		if minio.ToErrorResponse(err).Code == "NoSuchKey" {
			return nil, 0, ErrMissing
		}
		return nil, 0, err
	}
	return o, info.Size, nil
}

// Stat returns an object's size, or ErrMissing.
func (s *Store) Stat(ctx context.Context, key string) (int64, error) {
	info, err := s.api.StatObject(ctx, s.bucket, key, minio.StatObjectOptions{})
	if err != nil {
		if minio.ToErrorResponse(err).Code == "NoSuchKey" {
			return 0, ErrMissing
		}
		return 0, err
	}
	return info.Size, nil
}

// ErrMissing is an object that does not exist.
var ErrMissing = errors.New("object store: no such object")

// Delete removes key; a missing object is not an error.
func (s *Store) Delete(ctx context.Context, key string) error {
	err := s.api.RemoveObject(ctx, s.bucket, key, minio.RemoveObjectOptions{})
	if err != nil && minio.ToErrorResponse(err).Code == "NoSuchKey" {
		return nil
	}
	return err
}
