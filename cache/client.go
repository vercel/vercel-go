// Package cache reads and writes JSON values in Vercel Runtime Cache.
package cache

import (
	"bytes"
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

	"github.com/vercel/vercel-go/oidc"
)

// oidcTokenHeader carries the Vercel OIDC token of a Vercel Function, which
// receives it with each request.
const oidcTokenHeader = "X-Vercel-Oidc-Token" // #nosec G101 -- not a credential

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
	// construction. Redirects are disabled so that requests stay on the
	// Runtime Cache endpoint. Its transport must support concurrent use.
	HTTPClient *http.Client
}

// Client accesses Runtime Cache and may be shared by goroutines.
// Construct it with New. A nil or zero Client is not usable: its
// methods return an error.
type Client struct {
	endpoint   string
	headers    http.Header
	namespace  string
	separator  string
	hash       func(string) string
	timeout    time.Duration
	httpClient *http.Client
	// token returns the Vercel OIDC token that authenticates a request as the
	// workload. It is nil when the environment configures the request headers
	// instead.
	token func(context.Context) (string, error)
}

// ErrNotFound reports a missing or non-fresh cache entry.
var ErrNotFound = errors.New("runtime cache entry not found")

// errNotInitialized reports a Client that New did not create.
var errNotInitialized = errors.New("client is not initialized: create it with New")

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

// New creates a client. It returns an error when Runtime Cache is unavailable.
//
// The client sends its requests to RUNTIME_CACHE_ENDPOINT. When
// RUNTIME_CACHE_HEADERS is set, the client sends those headers with every
// request, and they say how the request is authenticated. Otherwise the client
// authenticates as the workload: it sends the Vercel OIDC token of the
// workload as a bearer token. That token comes from the file
// VERCEL_OIDC_TOKEN_FILE points at, or else from VERCEL_OIDC_TOKEN, and is read
// again for every operation, because the platform replaces it in place. The
// client sends the token only to an https endpoint: New returns an error when
// RUNTIME_CACHE_ENDPOINT is an http URL and the client would authenticate as
// the workload.
//
// A Vercel Function has no token in its environment. Use NewFromRequest there.
func New(options *ClientOptions) (*Client, error) {
	return newClient("", options)
}

// NewFromRequest creates a client for the handler of r. It is New, except that
// a client that authenticates as the workload does so with the Vercel OIDC
// token of r.
//
// A Vercel Function receives its token in the x-vercel-oidc-token header of
// each request. The header is read once here, so create a client for every
// request. If the header is missing, NewFromRequest behaves like New.
//
// Use NewFromRequest only if you can trust the header to contain your
// workload's token. Otherwise, use New to get credentials from the environment.
func NewFromRequest(r *http.Request, options *ClientOptions) (*Client, error) {
	if r == nil {
		return nil, newValidationError("r", "must not be nil")
	}
	return newClient(strings.TrimSpace(r.Header.Get(oidcTokenHeader)), options)
}

// newClient creates a client. requestToken is the Vercel OIDC token of the
// request the client is for, or empty when there is none.
func newClient(requestToken string, options *ClientOptions) (*Client, error) {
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
	// The environment either configures the headers of every request, which
	// say how it is authenticated, or leaves the client to authenticate as the
	// workload.
	headers := make(http.Header)
	var token func(context.Context) (string, error)
	switch encoded := os.Getenv("RUNTIME_CACHE_HEADERS"); {
	case encoded != "":
		headers, err = parseHeaders(encoded)
		if err != nil {
			return nil, err
		}
	case requestToken != "":
		token = func(context.Context) (string, error) { return requestToken, nil }
	default:
		// Only a workload with no token at all is rejected here. A token that
		// can't be read yet, or has expired, may be in place by the time of
		// the first operation, which reports it otherwise.
		_, err = oidc.GetToken(context.Background(), nil)
		if errors.Is(err, oidc.ErrNoToken) {
			return nil, newValidationError("RUNTIME_CACHE_HEADERS", "is not set, and no Vercel OIDC token is available to authenticate with instead")
		}
		token = func(ctx context.Context) (string, error) { return oidc.GetToken(ctx, nil) }
	}
	// The token of the workload is valid for other Vercel services too, and
	// the endpoint comes from the environment, so a mistake there must not
	// send the token unencrypted. Configured headers may still go to an http
	// endpoint, as before: the environment that names the endpoint also
	// chooses them.
	if token != nil && u.Scheme != "https" {
		return nil, newValidationError("RUNTIME_CACHE_ENDPOINT", "must be an https URL for a client that authenticates with the Vercel OIDC token of the workload, so that the token is never sent unencrypted")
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
		token:      token,
	}, nil
}

// parseHeaders decodes RUNTIME_CACHE_HEADERS, a JSON object of the headers to
// send with every request.
func parseHeaders(encoded string) (http.Header, error) {
	// Decode values separately: encoding/json accepts null into a string, but
	// runtime headers must contain actual strings.
	var raw map[string]json.RawMessage
	err := json.Unmarshal([]byte(encoded), &raw)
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
	return headers, nil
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
func (c *Client) request(parentCtx context.Context, operation, method, target string, headers http.Header, body []byte, handle func(*http.Response) error) error {
	ctx, cancel := context.WithTimeout(parentCtx, c.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("error creating request for operation %q: %w", operation, err)
	}
	req.Header = c.headers.Clone()
	for key, values := range headers {
		req.Header[key] = append([]string(nil), values...)
	}
	if c.token != nil {
		var token string
		token, err = c.token(ctx)
		if err != nil {
			return fmt.Errorf("authentication for operation %q failed: %w", operation, err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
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
