package objectstorage

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
)

const S3 = "aws-s3"
const OSS = "aliyun-oss"

type Config struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Driver         string `json:"driver"`
	Region         string `json:"region"`
	Bucket         string `json:"bucket"`
	Prefix         string `json:"prefix"`
	Endpoint       string `json:"api_endpoint"`
	Delivery       string `json:"delivery_base_url"`
	CredentialMode string `json:"credential_mode"`
	PathStyle      bool   `json:"path_style"`
}

type Secret struct {
	AccessKey string `json:"access_key"`
	SecretKey string `json:"secret_key"`
}

type Object struct {
	Body              io.ReadCloser
	Size              int64
	Type, ETag, Range string
}

type Store interface {
	Put(context.Context, string, io.Reader, int64, string) error
	Stat(context.Context, string) (Object, error)
	Open(context.Context, string, string) (Object, error)
	DeleteProbe(context.Context, string) error
}

type Driver struct {
	ID              string   `json:"id"`
	PathStyle       bool     `json:"supports_path_style"`
	CredentialModes []string `json:"credential_modes"`
	Label           string   `json:"label"`
	open            func(Config, Secret, *http.Client) (Store, error)
}

var drivers = []Driver{
	{ID: S3, Label: "AWS S3", PathStyle: true, CredentialModes: []string{"static", "role"}, open: newS3},
	{ID: OSS, Label: "Aliyun OSS", CredentialModes: []string{"static", "role"}, open: newOSS},
}

func Drivers() []Driver { return slices.Clone(drivers) }

var (
	ErrInvalid       = errors.New("Invalid storage configuration")
	ErrNotConfigured = errors.New("Object storage is not configured")
	ErrDenied        = errors.New("Object storage access denied")
	ErrNotFound      = errors.New("Stored object not found")
	ErrRange         = errors.New("Invalid object range")
	ErrUnavailable   = errors.New("Object storage unavailable")
)
var regionPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
var bucketPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
var prefixPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+(/[A-Za-z0-9_-]+)*$`)

func ValidBase(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" && !strings.ContainsAny(raw, "\\\r\n\t ") && !strings.Contains(u.Path, "..") && !strings.ContainsAny(u.Path, "\\\r\n\x00")
}

func (c Config) Validate() error {
	if len(c.Name) == 0 || len(c.Name) > 100 || !regionPattern.MatchString(c.Region) || !bucketPattern.MatchString(c.Bucket) || strings.Contains(c.Bucket, "..") || len(c.Prefix) > 128 || (c.Prefix != "" && !prefixPattern.MatchString(c.Prefix)) {
		return ErrInvalid
	}

	if c.Delivery != "" {
		if !ValidBase(c.Delivery) {
			return ErrInvalid
		}
		u, _ := url.Parse(c.Delivery)
		host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
		ip, ipErr := netip.ParseAddr(host)
		if ipErr == nil && (!ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback()) || host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".internal") || strings.Contains(host, ".vpce.") || strings.HasSuffix(host, "-internal.aliyuncs.com") {
			return ErrInvalid
		}
	}
	if c.Driver == OSS && strings.Contains(c.Bucket, ".") {
		return ErrInvalid
	}
	if c.Endpoint != "" {
		u, err := url.Parse(c.Endpoint)
		if err != nil || !ValidBase(c.Endpoint) || (u.Path != "" && u.Path != "/") {
			return ErrInvalid
		}
		// Custom signing endpoints receive credentials or signed requests. Only
		// deployment-approved origins may override the SDK's regional endpoint.
		allowed := false
		for host := range strings.SplitSeq(os.Getenv("OBJECT_STORAGE_ALLOWED_ENDPOINTS"), ",") {
			if strings.EqualFold(strings.TrimSpace(host), u.Host) {
				allowed = true
				break
			}
		}
		if c.Driver == OSS && u.Host == "oss-"+c.Region+"-internal.aliyuncs.com" {
			allowed = true
		}
		if !allowed {
			return ErrInvalid
		}
	}
	for _, d := range drivers {
		if d.ID == c.Driver && slices.Contains(d.CredentialModes, c.CredentialMode) && (!c.PathStyle || d.PathStyle) {
			return nil
		}
	}
	return ErrInvalid
}

func New(c Config, s Secret, h *http.Client) (Store, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if c.CredentialMode == "static" && (s.AccessKey == "" || s.SecretKey == "") {
		return nil, ErrNotConfigured
	}
	for _, d := range drivers {
		if d.ID == c.Driver {
			return d.open(c, s, h)
		}
	}
	return nil, ErrInvalid
}

func ProbeKey(key string) bool {
	return strings.HasPrefix(key, ".new-api-probes/") || strings.Contains(key, "/.new-api-probes/")
}

func storageError(ctx context.Context, err error, status int) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	switch status {
	case 401, 403:
		return ErrDenied
	case 404:
		return ErrNotFound
	case 416:
		return ErrRange
	}
	return ErrUnavailable
}
