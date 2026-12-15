package workspace

import (
	"context"
	"io"
	"time"

	"github.com/minio/minio-go/v7"
)

type ObjectStore interface {
	Put(ctx context.Context, bucket, path, contentType string, content io.Reader, size int64) error
	Open(ctx context.Context, bucket, path string) (io.ReadCloser, error)
	Copy(ctx context.Context, bucket, source, target, contentType string) error
	Remove(ctx context.Context, bucket, path string) error
	Walk(ctx context.Context, bucket, prefix string, visit func(path string, modified time.Time) error) error
}

type minioStore struct{ client *minio.Client }

func (s minioStore) Put(ctx context.Context, bucket, path, contentType string, content io.Reader, size int64) error {
	_, err := s.client.PutObject(ctx, bucket, path, content, size, minio.PutObjectOptions{ContentType: contentType})
	return err
}

func (s minioStore) Open(ctx context.Context, bucket, path string) (io.ReadCloser, error) {
	return s.client.GetObject(ctx, bucket, path, minio.GetObjectOptions{})
}

func (s minioStore) Copy(ctx context.Context, bucket, source, target, contentType string) error {
	_, err := s.client.CopyObject(ctx, minio.CopyDestOptions{
		Bucket: bucket, Object: target, ReplaceMetadata: true, ContentType: contentType,
	},
		minio.CopySrcOptions{Bucket: bucket, Object: source})
	return err
}

func (s minioStore) Remove(ctx context.Context, bucket, path string) error {
	return s.client.RemoveObject(ctx, bucket, path, minio.RemoveObjectOptions{})
}

func (s minioStore) Walk(ctx context.Context, bucket, prefix string, visit func(string, time.Time) error) error {
	for object := range s.client.ListObjectsIter(ctx, bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true}) {
		if object.Err != nil {
			return object.Err
		}
		if err := visit(object.Key, object.LastModified); err != nil {
			return err
		}
	}
	return ctx.Err()
}
