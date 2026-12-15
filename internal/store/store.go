// Package store writes exported state files to their destination: an S3
// bucket or a local directory.
package store

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// Store is a destination for state files.
type Store interface {
	// Put writes body at key. meta is attached to the object where the
	// destination supports it.
	Put(ctx context.Context, key string, body []byte, meta map[string]string) error
	// Location returns a printable address for key.
	Location(key string) string
}

// S3Options configure server-side encryption for an S3 destination.
type S3Options struct {
	// SSE is "", "AES256" or "aws:kms". Empty leaves it to the bucket's
	// default encryption.
	SSE string
	// KMSKeyID is the key to use with aws:kms. Empty uses the bucket's
	// default key.
	KMSKeyID string
	// Region overrides the region from the AWS configuration chain.
	Region string
}

// Open returns the store for dest: "s3://bucket[/prefix]" or a local
// directory path.
func Open(ctx context.Context, dest string, opts S3Options) (Store, error) {
	if !strings.HasPrefix(dest, "s3://") {
		if strings.Contains(dest, "://") {
			return nil, fmt.Errorf("unsupported destination %q: use s3://bucket/prefix or a local directory", dest)
		}
		return Dir(dest), nil
	}
	u, err := url.Parse(dest)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("invalid S3 destination %q: expected s3://bucket[/prefix]", dest)
	}
	switch opts.SSE {
	case "", "AES256", "aws:kms":
	default:
		return nil, fmt.Errorf("invalid --sse %q: expected AES256 or aws:kms", opts.SSE)
	}
	if opts.KMSKeyID != "" && opts.SSE == "AES256" {
		return nil, fmt.Errorf("--kms-key-id needs --sse aws:kms")
	}
	if opts.KMSKeyID != "" {
		opts.SSE = "aws:kms"
	}
	var loadOpts []func(*config.LoadOptions) error
	if opts.Region != "" {
		loadOpts = append(loadOpts, config.WithRegion(opts.Region))
	}
	cfg, err := config.LoadDefaultConfig(ctx, loadOpts...)
	if err != nil {
		return nil, fmt.Errorf("loading AWS configuration: %w", err)
	}
	return NewS3(s3.NewFromConfig(cfg), u.Host, u.Path, opts), nil
}

// S3 stores state files in a bucket.
type S3 struct {
	client *s3.Client
	bucket string
	prefix string
	opts   S3Options
}

// NewS3 returns a store writing to bucket under prefix.
func NewS3(client *s3.Client, bucket, prefix string, opts S3Options) *S3 {
	return &S3{client: client, bucket: bucket, prefix: strings.Trim(prefix, "/"), opts: opts}
}

func (s *S3) key(key string) string {
	if s.prefix == "" {
		return key
	}
	return s.prefix + "/" + key
}

func (s *S3) Put(ctx context.Context, key string, body []byte, meta map[string]string) error {
	in := &s3.PutObjectInput{
		Bucket:      aws.String(s.bucket),
		Key:         aws.String(s.key(key)),
		Body:        bytes.NewReader(body),
		ContentType: aws.String("application/json"),
		Metadata:    meta,
	}
	if s.opts.SSE != "" {
		in.ServerSideEncryption = types.ServerSideEncryption(s.opts.SSE)
	}
	if s.opts.KMSKeyID != "" {
		in.SSEKMSKeyId = aws.String(s.opts.KMSKeyID)
	}
	if _, err := s.client.PutObject(ctx, in); err != nil {
		return fmt.Errorf("uploading %s: %w", s.Location(key), err)
	}
	return nil
}

func (s *S3) Location(key string) string {
	return "s3://" + s.bucket + "/" + s.key(key)
}

// Dir stores state files under a local directory. State files hold
// secrets, so files are created readable by the owner only.
type Dir string

func (d Dir) Put(_ context.Context, key string, body []byte, _ map[string]string) error {
	clean := path.Clean("/" + key)[1:]
	if clean == "" {
		return fmt.Errorf("empty key")
	}
	dest := filepath.Join(string(d), filepath.FromSlash(clean))
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".tfc2s3-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(body); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dest)
}

func (d Dir) Location(key string) string {
	return filepath.Join(string(d), filepath.FromSlash(path.Clean("/" + key)[1:]))
}
