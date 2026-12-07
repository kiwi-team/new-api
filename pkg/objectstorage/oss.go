package objectstorage

import (
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss/credentials"
)

type ossStore struct {
	client *oss.Client
	bucket string
}

func newOSS(c Config, s Secret, h *http.Client) (Store, error) {
	var provider credentials.CredentialsProvider
	if c.CredentialMode == "static" {
		provider = credentials.NewStaticCredentialsProvider(s.AccessKey, s.SecretKey)
	} else {
		provider = credentials.NewEcsRoleCredentialsProvider()
	}
	cfg := oss.LoadDefaultConfig().WithRegion(c.Region).WithCredentialsProvider(provider).WithHttpClient(h)
	if c.Endpoint != "" {
		cfg.WithEndpoint(c.Endpoint)
	}
	return &ossStore{oss.NewClient(cfg), c.Bucket}, nil
}

func ossError(ctx context.Context, err error) error {
	var resp *oss.ServiceError
	status := 0
	if errors.As(err, &resp) {
		status = resp.StatusCode
	}
	return storageError(ctx, err, status)
}

func (s *ossStore) Put(ctx context.Context, key string, r io.Reader, size int64, typ string) error {
	in := &oss.PutObjectRequest{Bucket: &s.bucket, Key: &key, ContentType: &typ}
	if size >= 0 {
		in.ContentLength = &size
	}
	_, e := oss.NewUploader(s.client, func(o *oss.UploaderOptions) { o.ParallelNum = 2 }).UploadFrom(ctx, in, r)
	return ossError(ctx, e)
}

func (s *ossStore) Stat(ctx context.Context, key string) (Object, error) {
	o, e := s.client.HeadObject(ctx, &oss.HeadObjectRequest{Bucket: &s.bucket, Key: &key})
	if e != nil {
		return Object{}, ossError(ctx, e)
	}
	return Object{Size: o.ContentLength, Type: oss.ToString(o.ContentType), ETag: oss.ToString(o.ETag)}, nil
}

func (s *ossStore) Open(ctx context.Context, key, span string) (Object, error) {
	in := &oss.GetObjectRequest{Bucket: &s.bucket, Key: &key}
	if span != "" {
		in.Range = &span
	}
	o, e := s.client.GetObject(ctx, in)
	if e != nil {
		return Object{}, ossError(ctx, e)
	}
	return Object{Body: o.Body, Size: o.ContentLength, Type: oss.ToString(o.ContentType), ETag: oss.ToString(o.ETag), Range: oss.ToString(o.ContentRange)}, nil
}

func (s *ossStore) DeleteProbe(ctx context.Context, key string) error {
	if !ProbeKey(key) {
		return ErrInvalid
	}
	_, e := s.client.DeleteObject(ctx, &oss.DeleteObjectRequest{Bucket: &s.bucket, Key: &key})
	return ossError(ctx, e)
}
