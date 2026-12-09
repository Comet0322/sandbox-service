// Package objstore holds snapshots in an S3-compatible store. Pods never get
// its keys: they upload and download through short-lived presigned URLs for
// one object.
package objstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

type Store struct {
	api     *minio.Client
	presign *minio.Client
	bucket  string
	prefix  string
	ttl     time.Duration
}

type Config struct {
	Endpoint        string
	PresignEndpoint string
	Secure          bool
	Region          string
	Bucket          string
	Prefix          string
	AccessKey       string
	SealedKey       string
	PresignTTL      time.Duration
}

func New(c Config) (*Store, error) {
	mk := func(endpoint string) (*minio.Client, error) {
		return minio.New(endpoint, &minio.Options{
			Creds:  credentials.NewStaticV4(c.AccessKey, c.SealedKey, ""),
			Secure: c.Secure,
			Region: c.Region,
		})
	}
	api, err := mk(c.Endpoint)
	if err != nil {
		return nil, err
	}
	pe := c.PresignEndpoint
	if pe == "" {
		pe = c.Endpoint
	}
	presign, err := mk(pe)
	if err != nil {
		return nil, err
	}
	return &Store{api: api, presign: presign, bucket: c.Bucket, prefix: c.Prefix, ttl: c.PresignTTL}, nil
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

// Put uploads a snapshot from the service.
func (s *Store) Put(ctx context.Context, key string, data io.Reader, size int64) error {
	_, err := s.api.PutObject(ctx, s.bucket, key, data, size, minio.PutObjectOptions{ContentType: "application/zstd", NumThreads: 1})
	return err
}

// Open streams a snapshot to the service. The caller closes the reader.
func (s *Store) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	return s.api.GetObject(ctx, s.bucket, key, minio.GetObjectOptions{})
}

// PutURL is a presigned PUT for key.
func (s *Store) PutURL(ctx context.Context, key string) (string, error) {
	u, err := s.presign.PresignedPutObject(ctx, s.bucket, key, s.ttl)
	if err != nil {
		return "", err
	}
	return u.String(), nil
}

// GetURL is a presigned GET for key.
func (s *Store) GetURL(ctx context.Context, key string) (string, error) {
	u, err := s.presign.PresignedGetObject(ctx, s.bucket, key, s.ttl, url.Values{})
	if err != nil {
		return "", err
	}
	return u.String(), nil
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
