// Package store writes exported state files to their destination: an S3
// bucket or a local directory.
package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
)

// Store is a destination for state files.
type Store interface {
	// Put writes body at key. meta is attached to the object where the
	// destination supports it.
	Put(ctx context.Context, key string, body []byte, meta map[string]string) error
	// Location returns a printable address for key.
	Location(key string) string
}

// S3Options say how to reach and write to an S3 destination.
type S3Options struct {
	// SSE is "", "AES256" or "aws:kms". Empty leaves it to the bucket's
	// default encryption.
	SSE string
	// KMSKeyID is the key to use with aws:kms. Empty uses the bucket's
	// default key.
	KMSKeyID string
	// Region overrides the bucket's region, which is otherwise detected.
	Region string
	// Profile selects a named profile from the AWS configuration files.
	Profile string
	// AccessKeyID, SecretAccessKey and SessionToken are explicit
	// credentials. They take precedence over the credential chain and
	// are never written anywhere.
	AccessKeyID, SecretAccessKey, SessionToken string
}

// ErrNoCredentials means the AWS credential chain produced nothing usable.
var ErrNoCredentials = errors.New("no usable AWS credentials")

// ErrIdentity means credentials were found but AWS would not say whose
// they are: STS rejected them, or could not be reached. They may still be
// able to write to S3.
var ErrIdentity = errors.New("could not confirm the AWS identity")

// IsS3 reports whether dest names an S3 destination.
func IsS3(dest string) bool { return strings.HasPrefix(dest, "s3://") }

// ParseS3 splits "s3://bucket[/prefix]".
func ParseS3(dest string) (bucket, prefix string, err error) {
	u, perr := url.Parse(dest)
	if perr != nil || u.Scheme != "s3" || u.Host == "" {
		return "", "", fmt.Errorf("invalid S3 destination %q: expected s3://bucket[/prefix]", dest)
	}
	return u.Host, strings.Trim(u.Path, "/"), nil
}

// Validate checks that dest is a destination this tool can write to,
// without touching the network.
func Validate(dest string) error {
	switch {
	case strings.TrimSpace(dest) == "":
		return errors.New("a destination is required: s3://bucket[/prefix] or a local directory")
	case IsS3(dest):
		_, _, err := ParseS3(dest)
		return err
	case strings.Contains(dest, "://"):
		return fmt.Errorf("unsupported destination %q: use s3://bucket[/prefix] or a local directory", dest)
	}
	return nil
}

func (o *S3Options) normalize() error {
	switch o.SSE {
	case "", "AES256", "aws:kms":
	default:
		return fmt.Errorf("invalid --sse %q: expected AES256 or aws:kms", o.SSE)
	}
	if o.KMSKeyID != "" && o.SSE == "AES256" {
		return errors.New("--kms-key-id needs --sse aws:kms")
	}
	if o.KMSKeyID != "" {
		o.SSE = "aws:kms"
	}
	return nil
}

func loadConfig(ctx context.Context, opts S3Options) (aws.Config, error) {
	var loadOpts []func(*config.LoadOptions) error
	if opts.Region != "" {
		loadOpts = append(loadOpts, config.WithRegion(opts.Region))
	}
	if opts.Profile != "" {
		loadOpts = append(loadOpts, config.WithSharedConfigProfile(opts.Profile))
	}
	if opts.AccessKeyID != "" {
		loadOpts = append(loadOpts, config.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(opts.AccessKeyID, opts.SecretAccessKey, opts.SessionToken)))
	}
	cfg, err := config.LoadDefaultConfig(ctx, loadOpts...)
	if err != nil {
		return cfg, fmt.Errorf("loading AWS configuration: %w", err)
	}
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	return cfg, nil
}

// Identity is who the AWS credentials belong to.
type Identity struct {
	Account string
	ARN     string
}

// WhoAmI resolves the AWS credentials opts select and asks AWS whose they
// are. It returns ErrNoCredentials when there are none to use, and
// ErrIdentity when there are but STS would not identify them.
func WhoAmI(ctx context.Context, opts S3Options) (Identity, error) {
	cfg, err := loadConfig(ctx, opts)
	if err != nil {
		return Identity{}, fmt.Errorf("%w: %w", ErrNoCredentials, err)
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if _, err := cfg.Credentials.Retrieve(cctx); err != nil {
		if ctx.Err() != nil {
			return Identity{}, ctx.Err()
		}
		return Identity{}, fmt.Errorf("%w: %w", ErrNoCredentials, err)
	}
	out, err := sts.NewFromConfig(cfg).GetCallerIdentity(cctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		if ctx.Err() != nil {
			return Identity{}, ctx.Err()
		}
		return Identity{}, fmt.Errorf("%w: %w", ErrIdentity, err)
	}
	return Identity{Account: aws.ToString(out.Account), ARN: aws.ToString(out.Arn)}, nil
}

// BucketInfo is what CheckBucket learns about a bucket.
type BucketInfo struct {
	Region string
	// Versioning is "Enabled", "Suspended", or "" when it was never on.
	// It is "unknown" when the credentials may not read the setting.
	Versioning string
}

// regionOf asks S3 which region a bucket lives in. S3 answers this for any
// existing bucket without credentials. Tests replace it.
var regionOf = func(ctx context.Context, bucket string) string {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, "https://s3.amazonaws.com/"+url.PathEscape(bucket), nil)
	if err != nil {
		return ""
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	resp.Body.Close()
	return resp.Header.Get("x-amz-bucket-region")
}

// regions remembers each bucket's detected region, including a failed
// lookup, so that a slow network costs one short wait per run at most.
var regions sync.Map

func detectRegion(ctx context.Context, bucket string) string {
	if r, ok := regions.Load(bucket); ok {
		return r.(string)
	}
	r := regionOf(ctx, bucket)
	if ctx.Err() == nil {
		regions.Store(bucket, r)
	}
	return r
}

// client returns an S3 client for bucket, in the bucket's own region
// unless opts names one.
func client(ctx context.Context, bucket string, opts S3Options) (*s3.Client, string, error) {
	cfg, err := loadConfig(ctx, opts)
	if err != nil {
		return nil, "", err
	}
	if opts.Region == "" && os.Getenv("AWS_ENDPOINT_URL") == "" && os.Getenv("AWS_ENDPOINT_URL_S3") == "" {
		if r := detectRegion(ctx, bucket); r != "" {
			cfg.Region = r
		}
	}
	return s3.NewFromConfig(cfg), cfg.Region, nil
}

// CheckBucket confirms the bucket of an S3 destination exists and is
// reachable with the credentials opts select, and reports its versioning.
func CheckBucket(ctx context.Context, dest string, opts S3Options) (BucketInfo, error) {
	bucket, _, err := ParseS3(dest)
	if err != nil {
		return BucketInfo{}, err
	}
	c, region, err := client(ctx, bucket, opts)
	if err != nil {
		return BucketInfo{}, err
	}
	info := BucketInfo{Region: region}
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if _, err := c.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(bucket)}); err != nil {
		if parent.Err() != nil {
			return info, parent.Err()
		}
		var nf *types.NotFound
		switch {
		case errors.As(err, &nf), strings.Contains(err.Error(), "StatusCode: 404"):
			return info, fmt.Errorf("bucket %s does not exist", bucket)
		case strings.Contains(err.Error(), "StatusCode: 403"):
			return info, fmt.Errorf("these AWS credentials are not allowed to use bucket %s", bucket)
		}
		return info, fmt.Errorf("cannot reach bucket %s: %w", bucket, err)
	}
	v, err := c.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: aws.String(bucket)})
	if err != nil {
		info.Versioning = "unknown"
		return info, nil
	}
	info.Versioning = string(v.Status)
	return info, nil
}

// Open returns the store for dest: "s3://bucket[/prefix]" or a local
// directory path.
func Open(ctx context.Context, dest string, opts S3Options) (Store, error) {
	if err := Validate(dest); err != nil {
		return nil, err
	}
	if !IsS3(dest) {
		return Dir(dest), nil
	}
	if err := opts.normalize(); err != nil {
		return nil, err
	}
	bucket, prefix, err := ParseS3(dest)
	if err != nil {
		return nil, err
	}
	c, region, err := client(ctx, bucket, opts)
	if err != nil {
		return nil, err
	}
	s := NewS3(c, bucket, prefix, opts)
	s.region = region
	return s, nil
}

// S3 stores state files in a bucket.
type S3 struct {
	client *s3.Client
	bucket string
	prefix string
	region string
	opts   S3Options
}

// Region is the bucket's region, or "" when it is not known.
func (s *S3) Region() string { return s.region }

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

// Profiles lists the named profiles in the AWS configuration files.
func Profiles() []string {
	home, _ := os.UserHomeDir()
	files := []struct {
		path   string
		prefix bool // sections are written "[profile name]"
	}{
		{firstNonEmpty(os.Getenv("AWS_CONFIG_FILE"), filepath.Join(home, ".aws", "config")), true},
		{firstNonEmpty(os.Getenv("AWS_SHARED_CREDENTIALS_FILE"), filepath.Join(home, ".aws", "credentials")), false},
	}
	seen := map[string]bool{}
	var out []string
	for _, f := range files {
		data, err := os.ReadFile(f.path)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "[") || !strings.HasSuffix(line, "]") {
				continue
			}
			name := strings.TrimSpace(line[1 : len(line)-1])
			if f.prefix {
				if name != "default" && !strings.HasPrefix(name, "profile ") {
					continue // sso-session and services sections
				}
				name = strings.TrimSpace(strings.TrimPrefix(name, "profile "))
			}
			if name != "" && !seen[name] {
				seen[name] = true
				out = append(out, name)
			}
		}
	}
	return out
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
