// Package cache provides JSON access to Vercel Runtime Cache through the
// endpoint and credentials configured by the runtime. Configuration can come
// from environment variables or a rotating file; no request context is required.
package cache

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

// ClientOptions configures a client. Its zero value selects all defaults.
type ClientOptions struct {
	// Namespace prefixes hashed keys. Tags are never namespaced.
	Namespace string
	// NamespaceSeparator defaults to "$".
	NamespaceSeparator string
	// KeyHashFunction defaults to the JavaScript SDK's djb2 XOR hash over UTF-16.
	// A custom function must be safe for concurrent use.
	KeyHashFunction func(string) string
	// Timeout covers each request including reading its body. Zero uses
	// RUNTIME_CACHE_TIMEOUT (milliseconds), or 500 milliseconds when unset.
	Timeout time.Duration
	// HTTPClient is copied. Redirects are disabled to keep runtime headers on
	// their configured endpoint. Its transport must support concurrent use.
	HTTPClient *http.Client
}

// Client accesses Runtime Cache and may be shared by goroutines.
// Construct it with NewFromEnv.
type Client struct {
	configFile string
	endpoint   string
	headers    http.Header
	namespace  string
	separator  string
	hash       func(string) string
	timeout    time.Duration
	httpClient *http.Client
}

// ErrNotFound reports a missing or non-fresh cache entry.
var ErrNotFound = errors.New("runtime cache: entry not found")

// ValidationError identifies invalid configuration or operation input.
type ValidationError struct {
	Parameter string
	Message   string
}

func (e *ValidationError) Error() string { return "runtime cache: " + e.Parameter + ": " + e.Message }

// APIError reports an unexpected HTTP status. Response bodies and credentials
// are deliberately excluded.
type APIError struct {
	Operation  string
	StatusCode int
}

func (e *APIError) Error() string {
	return fmt.Sprintf("runtime cache %s: HTTP %d", e.Operation, e.StatusCode)
}

func invalid(field, message string) error {
	return &ValidationError{Parameter: field, Message: message}
}

// NewFromEnv selects RUNTIME_CACHE_CONFIG_FILE when set, otherwise it reads
// RUNTIME_CACHE_ENDPOINT and RUNTIME_CACHE_HEADERS (a JSON object of strings).
// The file path is captured at construction, but its contents are read on each
// operation to pick up credential rotation. The file need not exist yet.
// Static environment configuration is validated and captured at construction.
func NewFromEnv(options *ClientOptions) (*Client, error) {
	if os.Getenv("RUNTIME_CACHE_DISABLE_BUILD_CACHE") == "true" {
		return nil, invalid("RUNTIME_CACHE_DISABLE_BUILD_CACHE", "HTTP cache is disabled")
	}
	configFile := os.Getenv("RUNTIME_CACHE_CONFIG_FILE")
	var config connectionConfig
	if configFile == "" {
		var err error
		config, err = parseConnection(os.Getenv("RUNTIME_CACHE_ENDPOINT"), []byte(os.Getenv("RUNTIME_CACHE_HEADERS")), "RUNTIME_CACHE_ENDPOINT", "RUNTIME_CACHE_HEADERS")
		if err != nil {
			return nil, err
		}
	}
	var opts ClientOptions
	if options != nil {
		opts = *options
	}
	if opts.Timeout == 0 {
		opts.Timeout = 500 * time.Millisecond
		if rawTimeout := os.Getenv("RUNTIME_CACHE_TIMEOUT"); rawTimeout != "" {
			ms, err := strconv.ParseInt(rawTimeout, 10, 64)
			if err != nil || ms <= 0 || ms > int64((1<<63-1)/time.Millisecond) {
				return nil, invalid("RUNTIME_CACHE_TIMEOUT", "must be positive integer milliseconds within time.Duration range")
			}
			opts.Timeout = time.Duration(ms) * time.Millisecond
		}
	}
	if opts.Timeout < 0 {
		return nil, invalid("ClientOptions.Timeout", "must not be negative")
	}
	if !utf8.ValidString(opts.Namespace) {
		return nil, invalid("ClientOptions.Namespace", "must be valid UTF-8")
	}
	if !utf8.ValidString(opts.NamespaceSeparator) {
		return nil, invalid("ClientOptions.NamespaceSeparator", "must be valid UTF-8")
	}
	if opts.NamespaceSeparator == "" {
		opts.NamespaceSeparator = "$"
	}
	if opts.KeyHashFunction == nil {
		opts.KeyHashFunction = defaultKeyHash
	}
	client := &http.Client{}
	if opts.HTTPClient != nil {
		*client = *opts.HTTPClient
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{
		configFile: configFile, endpoint: config.endpoint, headers: config.headers,
		namespace: opts.Namespace, separator: opts.NamespaceSeparator, hash: opts.KeyHashFunction,
		timeout: opts.Timeout, httpClient: client,
	}, nil
}

func validHeaderName(s string) bool {
	if s == "" {
		return false
	}
	for _, ch := range s {
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || strings.ContainsRune("!#$%&'*+-.^_`|~", ch) {
			continue
		}
		return false
	}
	return true
}

func validHeaderValue(s string) bool {
	for _, ch := range s {
		if ch == 127 || (ch < 32 && ch != '\t') {
			return false
		}
	}
	return true
}

func defaultKeyHash(key string) string {
	hash := uint32(5381)
	for _, unit := range utf16.Encode([]rune(key)) {
		hash = hash*33 ^ uint32(unit)
	}
	return strconv.FormatUint(uint64(hash), 16)
}

func (c *Client) itemPath(key string) (string, error) {
	if !utf8.ValidString(key) {
		return "", invalid("key", "must be valid UTF-8")
	}
	wire := c.hash(key)
	if c.namespace != "" {
		wire = c.namespace + c.separator + wire
	}
	if !utf8.ValidString(wire) || wire == "" || wire == "." || wire == ".." || reservedItemKey(wire) {
		return "", invalid("key", "transformed key is invalid or reserved")
	}
	return url.PathEscape(wire), nil
}

// reservedItemKey mirrors the cache service's control routes and storage fields.
// Check after transformation: an application namespace can make a key safe.
func reservedItemKey(key string) bool {
	switch key {
	case "revalidate", "invalidate", "areTagsTouched", "mostRecentTagExpiration", "x-size":
		return true
	default:
		return strings.HasPrefix(key, "x-tags:")
	}
}

// request keeps the timeout active while the response body is consumed.
func (c *Client) request(ctx context.Context, operation, method, target string, headers http.Header, body string, handle func(*http.Response) error) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	err := ctx.Err()
	if err != nil {
		return fmt.Errorf("runtime cache %s: %w", operation, err)
	}
	config, err := c.connection()
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, config.endpoint+target, strings.NewReader(body))
	if err != nil {
		return fmt.Errorf("runtime cache %s: %w", operation, err)
	}
	req.Header = config.headers.Clone()
	for key, values := range headers {
		req.Header[key] = append([]string(nil), values...)
	}
	res, err := c.httpClient.Do(req)
	if err != nil {
		// Strip the URL, which may contain runtime routing information, while
		// retaining errors.Is support for cancellation and transport failures.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return fmt.Errorf("runtime cache %s: %w", operation, err)
	}
	defer res.Body.Close() //nolint:errcheck
	if handle == nil {
		return checkStatus(operation, res.StatusCode)
	}
	return handle(res)
}

func checkStatus(operation string, status int) error {
	if status != http.StatusOK {
		return &APIError{Operation: operation, StatusCode: status}
	}
	return nil
}
