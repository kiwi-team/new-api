package objectstorage

import (
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/credentials/ec2rolecreds"
	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

type s3Store struct {
	client *s3.Client
	bucket string
}

func newS3(c Config, s Secret, h *http.Client) (Store, error) {
	var provider aws.CredentialsProvider = ec2rolecreds.New()
	if c.CredentialMode == "static" {
		provider = credentials.NewStaticCredentialsProvider(s.AccessKey, s.SecretKey, "")
	}
	o := s3.Options{Region: c.Region, Credentials: aws.NewCredentialsCache(provider), UsePathStyle: c.PathStyle, HTTPClient: h}
	if c.Endpoint != "" {
		o.BaseEndpoint = &c.Endpoint
	}
	return &s3Store{s3.New(o), c.Bucket}, nil
}

func s3Error(ctx context.Context, err error) error {
	var resp interface{ HTTPStatusCode() int }
	status := 0
	if errors.As(err, &resp) {
		status = resp.HTTPStatusCode()
	}
	return storageError(ctx, err, status)
}

func (s *s3Store) Put(ctx context.Context, key string, r io.Reader, size int64, typ string) error {
	in := &s3.PutObjectInput{Bucket: &s.bucket, Key: &key, Body: r, ContentType: &typ}
	if size >= 0 {
		in.ContentLength = &size
	}
	_, err := manager.NewUploader(s.client, func(u *manager.Uploader) { u.Concurrency = 2 }).Upload(ctx, in)
	return s3Error(ctx, err)
}

func (s *s3Store) Stat(ctx context.Context, key string) (Object, error) {
	o, e := s.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &s.bucket, Key: &key})
	if e != nil {
		return Object{}, s3Error(ctx, e)
	}
	return Object{Size: aws.ToInt64(o.ContentLength), Type: aws.ToString(o.ContentType), ETag: aws.ToString(o.ETag)}, nil
}

func (s *s3Store) Open(ctx context.Context, key, span string) (Object, error) {
	in := &s3.GetObjectInput{Bucket: &s.bucket, Key: &key}
	if span != "" {
		in.Range = &span
	}
	o, e := s.client.GetObject(ctx, in)
	if e != nil {
		return Object{}, s3Error(ctx, e)
	}
	return Object{Body: o.Body, Size: aws.ToInt64(o.ContentLength), Type: aws.ToString(o.ContentType), ETag: aws.ToString(o.ETag), Range: aws.ToString(o.ContentRange)}, nil
}

func (s *s3Store) DeleteProbe(ctx context.Context, key string) error {
	if !ProbeKey(key) {
		return ErrInvalid
	}
	_, e := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &s.bucket, Key: &key})
	return s3Error(ctx, e)
}
