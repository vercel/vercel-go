// Package cache provides JSON access to Vercel Runtime Cache through the
// endpoint configured by the runtime. In Hive, the egress proxy injects the
// credential; this package does not read request headers or mint tokens.
package cache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// ClientOptions configures a client. Its zero value selects all defaults.
type ClientOptions struct {
	// Namespace prefixes hashed keys. Tags are never namespaced.
	Namespace string
	// NamespaceSeparator defaults to "$".
	NamespaceSeparator string
	// KeyHashFunction defaults to the lowercase hex SHA-256 of the key's UTF-8
	// bytes. A custom function must be safe for concurrent use.
	KeyHashFunction func(string) string
	// Timeout covers each request including reading its body. Zero uses
	// RUNTIME_CACHE_TIMEOUT (milliseconds), or 500 milliseconds when unset.
	Timeout time.Duration
	// HTTPClient defaults to http.DefaultClient. Either is copied at
	// construction. Redirects are disabled to keep runtime headers on their
	// configured endpoint. Its transport must support concurrent use.
	HTTPClient *http.Client
}

// Client accesses Runtime Cache and may be shared by goroutines.
// Construct it with NewFromEnv. A nil or zero Client is not usable: its
// methods return an error.
type Client struct {
	endpoint   string
	headers    http.Header
	namespace  string
	separator  string
	hash       func(string) string
	timeout    time.Duration
	httpClient *http.Client
}

// ErrNotFound reports a missing or non-fresh cache entry.
var ErrNotFound = errors.New("runtime cache entry not found")

// errNotInitialized reports a Client that NewFromEnv did not create.
var errNotInitialized = errors.New("client is not initialized: create it with NewFromEnv")

// ValidationError identifies invalid configuration or operation input.
type ValidationError struct {
	// Parameter names the environment variable, argument, or options field at
	// fault, such as "RUNTIME_CACHE_ENDPOINT", "key", or "SetOptions.Tags".
	Parameter string
	// Message describes the problem and already names Parameter.
	Message string
}

// Error returns the message, which names the parameter at fault.
func (e *ValidationError) Error() string { return e.Message }

// APIError reports an unexpected HTTP status. Response bodies and credentials
// are deliberately excluded.
type APIError struct {
	Operation  string
	StatusCode int
}

func (e *APIError) Error() string {
	return fmt.Sprintf("unexpected HTTP status %d for operation %q", e.StatusCode, e.Operation)
}

// newValidationError reports input or configuration rejected before a request
// is sent. problem completes a sentence that starts with parameter.
func newValidationError(parameter, problem string) *ValidationError {
	return &ValidationError{Parameter: parameter, Message: parameter + " " + problem}
}

// NewFromEnv reads RUNTIME_CACHE_ENDPOINT and RUNTIME_CACHE_HEADERS once.
// The latter must be a JSON object of strings; {} is valid for Hive's credential
// injection. Missing, invalid, or disabled configuration returns an error.
// There is no process-local fallback and no sc-* request-header support.
func NewFromEnv(options *ClientOptions) (*Client, error) {
	if os.Getenv("RUNTIME_CACHE_DISABLE_BUILD_CACHE") == "true" {
		return nil, newValidationError("RUNTIME_CACHE_DISABLE_BUILD_CACHE", "is true, which disables Runtime Cache")
	}
	endpoint := os.Getenv("RUNTIME_CACHE_ENDPOINT")
	u, err := url.Parse(endpoint)
	if err != nil || u == nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.Opaque != "" {
		return nil, newValidationError("RUNTIME_CACHE_ENDPOINT", "must be an absolute HTTP(S) URL")
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(endpoint, "#") {
		return nil, newValidationError("RUNTIME_CACHE_ENDPOINT", "must not contain user info, a query, or a fragment")
	}
	// Decode values separately: encoding/json accepts null into a string, but
	// runtime headers must contain actual strings.
	var raw map[string]json.RawMessage
	err = json.Unmarshal([]byte(os.Getenv("RUNTIME_CACHE_HEADERS")), &raw)
	if err != nil || raw == nil {
		return nil, newValidationError("RUNTIME_CACHE_HEADERS", "must be a JSON object of strings")
	}
	headers := make(http.Header, len(raw))
	for name, value := range raw {
		var s string
		if len(value) == 0 || value[0] != '"' || json.Unmarshal(value, &s) != nil || !validHeaderName(name) || !validHeaderValue(s) {
			return nil, newValidationError("RUNTIME_CACHE_HEADERS", "must contain valid HTTP header names and string values")
		}
		canonical := http.CanonicalHeaderKey(name)
		if _, exists := headers[canonical]; exists {
			return nil, newValidationError("RUNTIME_CACHE_HEADERS", "contains duplicate case-insensitive header names")
		}
		headers.Set(name, s)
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
				return nil, newValidationError("RUNTIME_CACHE_TIMEOUT", "must be a positive integer number of milliseconds within the time.Duration range")
			}
			opts.Timeout = time.Duration(ms) * time.Millisecond
		}
	}
	if opts.Timeout < 0 {
		return nil, newValidationError("ClientOptions.Timeout", "must not be negative")
	}
	if !utf8.ValidString(opts.Namespace) {
		return nil, newValidationError("ClientOptions.Namespace", "must be valid UTF-8")
	}
	if !utf8.ValidString(opts.NamespaceSeparator) {
		return nil, newValidationError("ClientOptions.NamespaceSeparator", "must be valid UTF-8")
	}
	if opts.NamespaceSeparator == "" {
		opts.NamespaceSeparator = "$"
	}
	if opts.KeyHashFunction == nil {
		opts.KeyHashFunction = defaultKeyHash
	}
	// Copy the client so that disabling redirects never mutates the caller's
	// client or http.DefaultClient.
	base := opts.HTTPClient
	if base == nil {
		base = http.DefaultClient
	}
	client := new(http.Client)
	*client = *base
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{
		endpoint:   strings.TrimRight(endpoint, "/") + "/",
		headers:    headers,
		namespace:  opts.Namespace,
		separator:  opts.NamespaceSeparator,
		hash:       opts.KeyHashFunction,
		timeout:    opts.Timeout,
		httpClient: client,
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

// defaultKeyHash returns the lowercase hex SHA-256 of the key's UTF-8 bytes.
// Callers reject invalid UTF-8 first, so no U+FFFD replacement is needed.
func defaultKeyHash(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// checkInitialized rejects a nil or zero Client, whose hash and httpClient are
// unset, so operations return an error instead of panicking.
func (c *Client) checkInitialized() error {
	if c == nil || c.hash == nil || c.httpClient == nil {
		return errNotInitialized
	}
	return nil
}

func (c *Client) itemURL(key string) (string, error) {
	if !utf8.ValidString(key) {
		return "", newValidationError("key", "must be valid UTF-8")
	}
	wire := c.hash(key)
	if c.namespace != "" {
		wire = c.namespace + c.separator + wire
	}
	if !utf8.ValidString(wire) || wire == "" || wire == "." || wire == ".." || reservedItemKey(wire) {
		return "", newValidationError("key", "is invalid or reserved after namespacing and hashing")
	}
	return c.endpoint + url.PathEscape(wire), nil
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
func (c *Client) request(parentCtx context.Context, operation, method, target string, headers http.Header, body string, handle func(*http.Response) error) error {
	ctx, cancel := context.WithTimeout(parentCtx, c.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, target, strings.NewReader(body))
	if err != nil {
		return fmt.Errorf("error creating request for operation %q: %w", operation, err)
	}
	req.Header = c.headers.Clone()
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
		return fmt.Errorf("request for operation %q failed: %w", operation, err)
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
