package blob

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	mathrand "math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultAPIURL            = "https://vercel.com/api/blob"
	apiVersion               = "12"
	tokenEnvironment         = "BLOB_READ_WRITE_TOKEN"  // #nosec G101 -- not a credential
	oidcTokenEnvironment     = "VERCEL_OIDC_TOKEN"      // #nosec G101 -- not a credential
	oidcTokenFileEnvironment = "VERCEL_OIDC_TOKEN_FILE" // #nosec G101 -- not a credential
	storeIDEnvironment       = "BLOB_STORE_ID"
	oidcTokenHeader          = "X-Vercel-Oidc-Token" // #nosec G101 -- not a credential
	maximumPathnameLength    = 950
	maximumErrorBodySize     = 64 << 10 // 64KB
	modulePath               = "github.com/vercel/vercel-go/blob"
	// readWriteTokenPrefix opens every Vercel Blob read-write token, with format vercel_blob_rw_<store>_<secret>
	readWriteTokenPrefix = "vercel_blob_rw_" // #nosec G101 -- a token prefix, not a credential

	retriesEnvironment = "VERCEL_BLOB_RETRIES"
	defaultRetries     = 10
	// The backoff matches vercel-py and vercel-rs, because the uncapped one in @vercel/blob can wait for minutes
	defaultRetryBaseDelay = 100 * time.Millisecond
	retryMaxDelay         = 2 * time.Second
)

// userAgent identifies this SDK on every request it sends to Vercel Blob
var userAgent = buildUserAgent(currentBuildInfo())

// currentBuildInfo returns nil for a binary built without module support, which carries no build information
func currentBuildInfo() *debug.BuildInfo {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return nil
	}

	return info
}

// buildUserAgent names the module version, the Go release, and the platform, such as "vercel-go/blob/v0.3.0 (go/1.25.6; linux/amd64)"
func buildUserAgent(info *debug.BuildInfo) string {
	goVersion := strings.TrimPrefix(runtime.Version(), "go")

	return fmt.Sprintf("vercel-go/blob/%s (go/%s; %s/%s)", moduleVersion(info), goVersion, runtime.GOOS, runtime.GOARCH)
}

// moduleVersion finds the version of this module that info was built with
//
// It is a release tag or pseudo-version in a program that depends on this module and "(devel)" in this repository's own binaries, which is what tells a real caller apart from a test run
func moduleVersion(info *debug.BuildInfo) string {
	const develVersion = "(devel)"

	if info == nil {
		return develVersion
	}
	if info.Main.Path == modulePath && info.Main.Version != "" {
		return info.Main.Version
	}
	for _, dependency := range info.Deps {
		if dependency.Path != modulePath {
			continue
		}
		// A replacement decides the code that was built, so the version in the require line no longer describes it, and a local directory has no version at all
		if dependency.Replace != nil {
			if dependency.Replace.Version != "" {
				return dependency.Replace.Version
			}

			return develVersion
		}
		if dependency.Version != "" {
			return dependency.Version
		}
	}

	return develVersion
}

// Client calls the Vercel Blob server API
//
// It retries a request that fails for a transient reason up to VERCEL_BLOB_RETRIES times, 10 by default, waiting 100ms and doubling the wait up to 2 seconds
//
// Downloads, PutStream without Multipart, and UploadPartStream are not retried
type Client struct {
	apiURL  string
	storeID string
	access  Access
	// staticToken holds a credential resolved once at construction, which suits a read-write token naming a fixed store or the OIDC token of one request
	staticToken string
	// tokenSource resolves the credential for every request instead, and a client that has one never also holds a static token
	tokenSource TokenSource
	// credential names the constructor parameter or environment variable the credential came from, so an error about the credential points at what to change
	credential string
	httpClient *http.Client

	retries        int
	retryBaseDelay time.Duration
}

// NewFromEnv creates a client that authenticates with the environment
//
// It suits code with no incoming request, which mostly means a build container, and a request handler should use NewFromRequest instead, because a deployed Vercel Function has no VERCEL_OIDC_TOKEN in its environment
// It prefers the Vercel OIDC token next to a store ID in BLOB_STORE_ID, and otherwise uses the read-write token in BLOB_READ_WRITE_TOKEN
// The OIDC token comes from VERCEL_OIDC_TOKEN, or from the file VERCEL_OIDC_TOKEN_FILE points at when VERCEL_OIDC_TOKEN is empty, because Vercel refreshes either in place
// VERCEL_OIDC_TOKEN is read again for every request, while a token from the file is kept until 30 minutes before it expires, and read again for every request when it has no expiry to go by
// A token file that cannot be read or is empty is rejected, as is a read-write token naming a store other than BLOB_STORE_ID, and an environment with no credential at all fails on the first request instead
func NewFromEnv(options *ClientOptions) (*Client, error) {
	client, err := newClient(options)
	if err != nil {
		return nil, err
	}

	// The platform credential is preferred because it is short-lived, and an OIDC token embeds no store, so it is only usable next to a store ID
	// A client on it never reads BLOB_READ_WRITE_TOKEN, so it holds one credential and cannot sign for a store it does not address
	storeID := normalizeStoreID(os.Getenv(storeIDEnvironment))
	if storeID != "" && strings.TrimSpace(os.Getenv(oidcTokenEnvironment)) != "" {
		client.storeID = storeID
		client.tokenSource = environmentOIDCToken
		client.credential = oidcTokenEnvironment

		return client, nil
	}

	// The same credential can arrive as a file instead, which is read once here so a path leading nowhere fails now rather than on the first request
	tokenFile := os.Getenv(oidcTokenFileEnvironment)
	if storeID != "" && tokenFile != "" {
		source := &oidcTokenFile{path: tokenFile}
		_, err = source.token(context.Background())
		if err != nil {
			return nil, newValidationError(oidcTokenFileEnvironment, err.Error())
		}

		client.storeID = storeID
		client.tokenSource = source.token
		client.credential = oidcTokenFileEnvironment

		return client, nil
	}

	// Otherwise the read-write token names the store it addresses
	client.staticToken = strings.TrimSpace(os.Getenv(tokenEnvironment))
	client.credential = tokenEnvironment
	client.storeID = readWriteTokenStore(client.staticToken)

	// The token both authenticates requests and signs client upload tokens, so one naming another store contradicts the store the environment selects
	if storeID != "" && client.storeID != "" && storeID != client.storeID {
		return nil, newValidationError(tokenEnvironment, "the read-write token addresses store "+client.storeID+" while "+storeIDEnvironment+" addresses store "+storeID)
	}

	return client, nil
}

// NewFromToken creates a client that authenticates with a Vercel Blob read-write token, which names the store it addresses
//
// It never falls back to the environment
func NewFromToken(token string, options *ClientOptions) (*Client, error) {
	// An explicit credential that is empty is a mistake rather than a request for the default
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, newValidationError("token", "token is required")
	}

	client, err := newClient(options)
	if err != nil {
		return nil, err
	}

	// A read-write token embeds the store it addresses, so the client needs no separate configuration
	client.staticToken = token
	client.credential = "token"
	client.storeID = readWriteTokenStore(token)

	return client, nil
}

// NewFromTokenSource creates a client that resolves its token for every request, which suits a credential the platform rotates
//
// A source that returns OIDC tokens needs StoreID, because an OIDC token embeds no store
// The source has not run yet when the client is created, so a request fails instead when it returns a token naming no store and StoreID is empty
func NewFromTokenSource(source TokenSource, options *NewFromTokenSourceOptions) (*Client, error) {
	if source == nil {
		return nil, newValidationError("source", "token source is required")
	}

	value := optionsValue(options)
	client, err := newClient(&value.ClientOptions)
	if err != nil {
		return nil, err
	}

	// A token resolved per request may address a store of its own, which is read from the token it returns rather than guessed here
	client.tokenSource = source
	client.credential = "source"
	client.storeID = normalizeStoreID(value.StoreID)

	return client, nil
}

// NewFromRequest creates a client that authenticates with the Vercel OIDC token of an incoming request
//
// It is the constructor to start with, because the same code works on Vercel and off it
// A Vercel Function receives the token in the x-vercel-oidc-token request header, which is read once here, so create a client for every request
// Without that header, as in local development, the client falls back to VERCEL_OIDC_TOKEN and reads it again for every request, because Vercel refreshes it in place
// An OIDC token embeds no store, so storeID is required, and the client cannot sign client upload tokens
func NewFromRequest(r *http.Request, storeID string, options *ClientOptions) (*Client, error) {
	// Validate the arguments before reading a credential from either place
	if r == nil {
		return nil, newValidationError("r", "request is required")
	}
	storeID = normalizeStoreID(storeID)
	if storeID == "" {
		return nil, newValidationError("storeID", "store ID is required, because an OIDC token embeds no store")
	}

	client, err := newClient(options)
	if err != nil {
		return nil, err
	}
	client.storeID = storeID

	// The header carries the credential the platform issued for this request, so it wins over the environment
	token := strings.TrimSpace(r.Header.Get(oidcTokenHeader))
	if token != "" {
		client.staticToken = token
		client.credential = "r"

		return client, nil
	}

	// Local development and builds carry the token in the environment instead
	if strings.TrimSpace(os.Getenv(oidcTokenEnvironment)) == "" {
		return nil, newValidationError("r", "no OIDC token found: the request has no "+oidcTokenHeader+" header and "+oidcTokenEnvironment+" is empty")
	}
	client.tokenSource = environmentOIDCToken
	client.credential = oidcTokenEnvironment

	return client, nil
}

// newClient applies the options every constructor shares, leaving the credential and the store to the caller
func newClient(options *ClientOptions) (*Client, error) {
	value := optionsValue(options)

	// The store class selects the object domain, so a typo must not silently read from the wrong one
	access := value.Access
	if access == "" {
		access = AccessPublic
	}
	err := validateAccess(access)
	if err != nil {
		return nil, err
	}

	// Validate the endpoint early because every operation depends on it
	apiURL, err := validateAPIURL(value.APIURL)
	if err != nil {
		return nil, err
	}

	// Use caller-owned transports when supplied so applications control timeouts and instrumentation
	httpClient := value.HTTPClient
	if httpClient == nil {
		httpClient = http.DefaultClient
	}

	return &Client{
		apiURL:         apiURL,
		access:         access,
		httpClient:     httpClient,
		retries:        retriesFromEnvironment(),
		retryBaseDelay: defaultRetryBaseDelay,
	}, nil
}

func retriesFromEnvironment() int {
	retries, err := strconv.Atoi(strings.TrimSpace(os.Getenv(retriesEnvironment)))
	if err != nil || retries < 0 {
		return defaultRetries
	}

	return retries
}

// retryBackoff doubles the wait for each retry up to retryMaxDelay, and adds up to as much again at random
func (c *Client) retryBackoff(retry int) time.Duration {
	// Limiting the shift keeps a large VERCEL_BLOB_RETRIES from overflowing
	delay := min(c.retryBaseDelay<<min(retry-1, 5), retryMaxDelay)

	// #nosec G404 -- the jitter only spreads retries out, so it needs no unpredictability
	return delay + mathrand.N(delay+1)
}

// validateAPIURL normalizes the control-plane endpoint and rejects one no request could be built from
func validateAPIURL(apiURL string) (string, error) {
	apiURL = strings.TrimRight(apiURL, "/")
	if apiURL == "" {
		return defaultAPIURL, nil
	}

	parsed, err := url.Parse(apiURL)
	if err != nil {
		return "", newValidationError("ClientOptions.APIURL", fmt.Sprintf("parse API URL: %v", err))
	}
	switch {
	case parsed.Scheme == "" || parsed.Host == "":
		return "", newValidationError("ClientOptions.APIURL", "API URL must be absolute")
	case parsed.Scheme != "http" && parsed.Scheme != "https":
		return "", newValidationError("ClientOptions.APIURL", "API URL scheme must be http or https")
	case parsed.RawQuery != "" || parsed.Fragment != "":
		return "", newValidationError("ClientOptions.APIURL", "API URL cannot contain a query or fragment")
	}

	return apiURL, nil
}

// environmentOIDCToken resolves the platform credential for one operation
func environmentOIDCToken(context.Context) (string, error) {
	token := strings.TrimSpace(os.Getenv(oidcTokenEnvironment))
	if token == "" {
		return "", errors.New(oidcTokenEnvironment + " is empty")
	}

	return token, nil
}

// oidcTokenFileRefreshMargin is how long before its expiry a token read from VERCEL_OIDC_TOKEN_FILE is read again, which leaves the platform time to have written its replacement
const oidcTokenFileRefreshMargin = 30 * time.Minute

// oidcTokenFile resolves the platform credential from the file VERCEL_OIDC_TOKEN_FILE points at
//
// The platform refreshes the file in place, so the token is read again once it nears its expiry, and kept until then so requests don't each read the file
type oidcTokenFile struct {
	path string

	lock sync.Mutex
	// cached is the token last read from the file, which is reused until refreshAt
	cached    string
	refreshAt time.Time
}

// token resolves the credential for one operation, reading the file only when the cached token is missing or nears its expiry
func (f *oidcTokenFile) token(context.Context) (string, error) {
	f.lock.Lock()
	defer f.lock.Unlock()

	if f.cached != "" && time.Now().Before(f.refreshAt) {
		return f.cached, nil
	}

	// #nosec G304 -- the path comes from the environment, which is as trusted as the token it points at
	data, err := os.ReadFile(f.path)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", oidcTokenFileEnvironment, err)
	}

	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", errors.New(oidcTokenFileEnvironment + " points at an empty file: " + f.path)
	}

	// A token with no readable expiry, or one closer than the margin, leaves refreshAt in the past, so the next request reads the file again
	f.cached = token
	f.refreshAt = time.Time{}
	expiresAt, ok := jwtExpiry(token)
	if ok {
		f.refreshAt = expiresAt.Add(-oidcTokenFileRefreshMargin)
	}

	return token, nil
}

// jwtExpiry reports when a JWT expires according to its exp claim, and false for a token that is not a JWT or has no such claim
//
// The signature is not verified, which is fine for deciding when to read a token again but never for trusting one
func jwtExpiry(token string) (time.Time, bool) {
	_, rest, ok := strings.Cut(token, ".")
	if !ok {
		return time.Time{}, false
	}
	encodedPayload, _, ok := strings.Cut(rest, ".")
	if !ok {
		return time.Time{}, false
	}

	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(encodedPayload, "="))
	if err != nil {
		return time.Time{}, false
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	err = json.Unmarshal(payload, &claims)
	if err != nil || claims.Exp <= 0 {
		return time.Time{}, false
	}

	return time.Unix(claims.Exp, 0), true
}

// normalizeStoreID accepts either spelling Vercel uses for a store identifier
func normalizeStoreID(storeID string) string {
	return strings.TrimPrefix(strings.TrimSpace(storeID), "store_")
}

// StoreID returns the normalized store identifier used for pathname downloads
func (c *Client) StoreID() string {
	return c.storeID
}

// APIURL returns the control-plane endpoint used by the client
func (c *Client) APIURL() string {
	return c.apiURL
}

// Access returns the store visibility every operation on this client addresses
func (c *Client) Access() Access {
	return c.access
}

// errNoToken reports a client that has no credential to authenticate with
var errNoToken = errors.New("no token found: set " + tokenEnvironment + ", or " + storeIDEnvironment + " with " + oidcTokenEnvironment + " or " + oidcTokenFileEnvironment + ", or create the client with NewFromToken, NewFromTokenSource, or NewFromRequest")

// token resolves the credential a request authenticates with
//
// A source is resolved for every request, because the credential it returns is one the platform rotates, while a static token was resolved once at construction
func (c *Client) token(ctx context.Context) (string, error) {
	if c.tokenSource != nil {
		token, err := c.tokenSource(ctx)
		if err != nil {
			return "", fmt.Errorf("resolve token: %w", err)
		}

		token = strings.TrimSpace(token)
		if token == "" {
			return "", errNoToken
		}

		// A token naming no store, such as an OIDC token, is only knowable once the source returns one, and no request can address a store without either
		if c.storeID == "" && readWriteTokenStore(token) == "" {
			return "", newValidationError("NewFromTokenSourceOptions.StoreID", "a store ID is required when the token source returns a token other than a Vercel Blob read-write token")
		}

		return token, nil
	}

	if c.staticToken == "" {
		return "", errNoToken
	}

	return c.staticToken, nil
}

// newAPIRequest builds the common authenticated envelope used by control-plane calls
func (c *Client) newAPIRequest(ctx context.Context, method string, path string, body io.Reader) (*http.Request, error) {
	// Resolve authentication for this operation before constructing the request
	token, err := c.token(ctx)
	if err != nil {
		return nil, err
	}

	endpoint := c.apiURL + path
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	// Match the request metadata used by the official SDK
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Api-Version", apiVersion)
	req.Header.Set("X-Api-Blob-Request-Id", requestID(c.requestStoreID(token)))
	req.Header.Set("X-Api-Blob-Request-Attempt", "0")
	req.Header.Set("User-Agent", userAgent)
	if c.storeID != "" {
		req.Header.Set("X-Vercel-Blob-Store-Id", c.storeID)
	}

	return req, nil
}

// do sends a request, retrying transient failures, and decodes a successful response into output
//
// detail names what the operation addressed, which the typed errors report back to the caller
func (c *Client) do(req *http.Request, output any, detail errorDetail) error {
	resendable := req.Body == nil || req.GetBody != nil
	for retry := 1; ; retry++ {
		retryable, err := c.send(req, output, detail)
		if err == nil || !retryable || !resendable || retry > c.retries {
			return err
		}

		err = waitToRetry(req.Context(), c.retryBackoff(retry))
		if err != nil {
			return err
		}
		req, err = retryRequest(req, retry)
		if err != nil {
			return err
		}
	}
}

// send makes one attempt, and reports whether a failure is worth retrying
func (c *Client) send(req *http.Request, output any, detail errorDetail) (bool, error) {
	// Keep the transport injectable so callers and tests can own all network behavior
	res, err := c.httpClient.Do(req)
	if err != nil {
		ctxErr := req.Context().Err()
		if ctxErr != nil {
			return false, fmt.Errorf("%w: %w", ErrRequestAborted, ctxErr)
		}
		return true, fmt.Errorf("request failed: %w", err)
	}
	//nolint:errcheck // The response has already been consumed before this returns
	defer res.Body.Close()

	// Decode rejected responses into stable error categories
	if res.StatusCode < http.StatusOK || res.StatusCode >= http.StatusMultipleChoices {
		detail.storeID = c.storeID
		err = responseError(res, detail)
		return retryableRejection(err), err
	}

	// Some successful operations deliberately return no representation
	if output == nil || res.StatusCode == http.StatusNoContent {
		return false, nil
	}

	// The service already acted on the request, so a body that fails to decode is not retried
	err = json.NewDecoder(res.Body).Decode(output)
	if err != nil {
		return false, fmt.Errorf("error parsing response body: %w", err)
	}

	return false, nil
}

// retryableRejection reports whether a rejection is an unknown error or the service being unavailable
func retryableRejection(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		// The error body could not be read
		return true
	}

	switch apiErr.Code {
	case "unknown_error", "service_unavailable", "internal_server_error":
		return true
	default:
		return false
	}
}

func waitToRetry(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return fmt.Errorf("%w: %w", ErrRequestAborted, ctx.Err())
	case <-timer.C:
		return nil
	}
}

// retryRequest copies a request for its next attempt, keeping the request ID that ties the attempts together
func retryRequest(req *http.Request, retry int) (*http.Request, error) {
	next := req.Clone(req.Context())
	if req.GetBody != nil {
		body, err := req.GetBody()
		if err != nil {
			return nil, fmt.Errorf("rewind request body: %w", err)
		}
		next.Body = body
	}
	next.Header.Set("X-Api-Blob-Request-Attempt", strconv.Itoa(retry))

	return next, nil
}

// requestStoreID uses the configured store first and falls back to a read-write token
func (c *Client) requestStoreID(token string) string {
	if c.storeID != "" {
		return c.storeID
	}

	return readWriteTokenStore(token)
}

// requestID creates the diagnostic identifier Vercel associates with retries
func requestID(storeID string) string {
	now := strconv.FormatInt(time.Now().UnixMilli(), 10)

	var random [8]byte
	_, err := rand.Read(random[:])
	if err != nil {
		return storeID + ":" + now
	}

	return storeID + ":" + now + ":" + hex.EncodeToString(random[:])
}

// readWriteTokenStore reports the store a Vercel Blob read-write token addresses, and an empty string for any other credential
//
// Only a read-write token names a store, so an OIDC token or anything else malformed is reported as naming none rather than parsed for one
func readWriteTokenStore(token string) string {
	if !strings.HasPrefix(token, readWriteTokenPrefix) {
		return ""
	}

	// Cutting the remainder keeps the store as a slice of the token, so classifying a credential allocates nothing
	storeID, secret, separated := strings.Cut(token[len(readWriteTokenPrefix):], "_")
	if !separated || storeID == "" || secret == "" {
		return ""
	}

	return storeID
}

// validatePathname applies the limits enforced by the official SDK before a write
func validatePathname(pathname string) error {
	switch {
	case pathname == "":
		return newValidationError("pathname", "pathname is required")
	case len(pathname) > maximumPathnameLength:
		return newValidationError("pathname", fmt.Sprintf("pathname is too long: maximum length is %d", maximumPathnameLength))
	case strings.Contains(pathname, "//"):
		return newValidationError("pathname", `pathname cannot contain "//": encode it if needed`)
	default:
		return nil
	}
}

// validateAccess prevents requests from silently targeting a different class of store
func validateAccess(access Access) error {
	if access != AccessPublic && access != AccessPrivate {
		return newValidationError("ClientOptions.Access", `access must be "public" or "private"`)
	}

	return nil
}
