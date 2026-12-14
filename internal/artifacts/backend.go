package artifacts

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/minio/minio-go/v7/pkg/lifecycle"
)

// MaxPresign is the longest a link may live: the S3 limit for a signed URL.
const MaxPresign = 7 * 24 * time.Hour

// Region is fixed, so that signing a link makes no network call.
const Region = "us-east-1"

// ErrNoPublicURL is what PresignGet says while the public address of the store is not set.
var ErrNoPublicURL = errors.New("no public URL set")

// Backend is the object store.
type Backend interface {
	EnsureBucket(ctx context.Context) error
	Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) error
	Remove(ctx context.Context, key string) error
	// PresignGet returns a link that opens the object for expiry, signed for the public address. It makes no request.
	PresignGet(ctx context.Context, key string, expiry time.Duration) (string, error)
	// Get opens the object for reading; the caller closes it.
	Get(ctx context.Context, key string) (io.ReadCloser, error)
	// SetLifecycle replaces the bucket's expiry rules: key prefix to days. An empty map removes them.
	SetLifecycle(ctx context.Context, prefixDays map[string]int) error
}

// S3 is a Backend over minio-go.
type S3 struct {
	Bucket string
	// PublicURL says the address links are signed for, read at each link; empty means none is set yet.
	PublicURL func() string

	client *minio.Client
	creds  *credentials.Credentials
}

// NewS3 connects to the store at endpoint (host:port, no scheme). Nothing is sent until the first call.
func NewS3(endpoint, bucket, accessKey, secretKey string, secure bool, publicURL func() string) (*S3, error) {
	creds := credentials.NewStaticV4(accessKey, secretKey, "")
	c, err := minio.New(endpoint, &minio.Options{Creds: creds, Secure: secure, Region: Region, BucketLookup: minio.BucketLookupPath})
	if err != nil {
		return nil, errors.New("the store address is not valid")
	}
	return &S3{Bucket: bucket, PublicURL: publicURL, client: c, creds: creds}, nil
}

func (s *S3) EnsureBucket(ctx context.Context) error {
	ok, err := s.client.BucketExists(ctx, s.Bucket)
	if err != nil {
		return err
	}
	if ok {
		return nil
	}
	return s.client.MakeBucket(ctx, s.Bucket, minio.MakeBucketOptions{Region: Region})
}

func (s *S3) Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) error {
	_, err := s.client.PutObject(ctx, s.Bucket, key, r, size, minio.PutObjectOptions{ContentType: contentType})
	return err
}

func (s *S3) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	o, err := s.client.GetObject(ctx, s.Bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, err
	}
	if _, err := o.Stat(); err != nil {
		o.Close()
		return nil, err
	}
	return o, nil
}

func (s *S3) Remove(ctx context.Context, key string) error {
	return s.client.RemoveObject(ctx, s.Bucket, key, minio.RemoveObjectOptions{})
}

func (s *S3) PresignGet(ctx context.Context, key string, expiry time.Duration) (string, error) {
	pub := ""
	if s.PublicURL != nil {
		pub = strings.TrimSpace(s.PublicURL())
	}
	if pub == "" {
		return "", ErrNoPublicURL
	}
	u, err := url.Parse(pub)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("the public URL %q is not an http(s) address", pub)
	}
	// The signature covers the host, so the link is signed by a client that knows the public address and none other.
	c, err := minio.New(u.Host, &minio.Options{Creds: s.creds, Secure: u.Scheme == "https", Region: Region,
		BucketLookup: minio.BucketLookupPath})
	if err != nil {
		return "", errors.New("the public URL is not valid")
	}
	if expiry > MaxPresign {
		expiry = MaxPresign
	}
	if expiry < time.Second {
		expiry = time.Second
	}
	link, err := c.PresignedGetObject(ctx, s.Bucket, key, expiry, nil)
	if err != nil {
		return "", err
	}
	return link.String(), nil
}

func (s *S3) SetLifecycle(ctx context.Context, prefixDays map[string]int) error {
	cfg := lifecycle.NewConfiguration()
	prefixes := make([]string, 0, len(prefixDays))
	for p := range prefixDays {
		prefixes = append(prefixes, p)
	}
	sort.Strings(prefixes)
	for i, p := range prefixes {
		cfg.Rules = append(cfg.Rules, lifecycle.Rule{
			ID: fmt.Sprintf("gc-%d", i+1), Status: "Enabled",
			RuleFilter: lifecycle.Filter{Prefix: p},
			Expiration: lifecycle.Expiration{Days: lifecycle.ExpirationDays(prefixDays[p])},
		})
	}
	return s.client.SetBucketLifecycle(ctx, s.Bucket, cfg)
}

// Fake is an in-memory Backend for tests.
type Fake struct {
	mu        sync.Mutex
	Objects   map[string][]byte
	Types     map[string]string
	Lifecycle map[string]int
	Public    string // the address links are made for; empty means none
	Presigned []time.Duration
	FailPut   error
	FailRm    error
	FailLife  error
	Bucket    bool
}

// NewFake makes an empty store whose links are for files.example.org.
func NewFake() *Fake {
	return &Fake{Objects: map[string][]byte{}, Types: map[string]string{}, Public: "https://files.example.org"}
}

func (f *Fake) EnsureBucket(context.Context) error {
	f.mu.Lock()
	f.Bucket = true
	f.mu.Unlock()
	return nil
}

func (f *Fake) Put(_ context.Context, key string, r io.Reader, size int64, contentType string) error {
	data, err := io.ReadAll(r)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.FailPut != nil {
		return f.FailPut
	}
	if err != nil {
		return err
	}
	if int64(len(data)) != size {
		return fmt.Errorf("size %d announced, %d sent", size, len(data))
	}
	f.Objects[key], f.Types[key] = data, contentType
	return nil
}

func (f *Fake) Get(_ context.Context, key string) (io.ReadCloser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	data, ok := f.Objects[key]
	if !ok {
		return nil, errors.New("no such object")
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

func (f *Fake) Remove(_ context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.FailRm != nil {
		return f.FailRm
	}
	delete(f.Objects, key)
	return nil
}

func (f *Fake) PresignGet(_ context.Context, key string, expiry time.Duration) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Public == "" {
		return "", ErrNoPublicURL
	}
	if expiry > MaxPresign {
		return "", errors.New("expiry above 7 days")
	}
	f.Presigned = append(f.Presigned, expiry)
	return fmt.Sprintf("%s/%s?expires=%d", f.Public, key, int(expiry.Seconds())), nil
}

func (f *Fake) SetLifecycle(_ context.Context, m map[string]int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.FailLife != nil {
		return f.FailLife
	}
	f.Lifecycle = map[string]int{}
	for k, v := range m {
		f.Lifecycle[k] = v
	}
	return nil
}

// Has says whether the object is stored.
func (f *Fake) Has(key string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.Objects[key]
	return ok
}

// Credentials reads RUSTFS_ACCESS_KEY and RUSTFS_SECRET_KEY from the text of an env file. No error holds a value.
func Credentials(text string) (access, secret string, err error) {
	for _, line := range strings.Split(text, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		switch strings.TrimSpace(k) {
		case "RUSTFS_ACCESS_KEY":
			access = v
		case "RUSTFS_SECRET_KEY":
			secret = v
		}
	}
	if access == "" || secret == "" {
		return "", "", errors.New("the file has no RUSTFS_ACCESS_KEY and RUSTFS_SECRET_KEY")
	}
	return access, secret, nil
}
