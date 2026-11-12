package schedules

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
)

const (
	defaultBaseURL           = "https://vercel-schedules.com"
	baseURLEnvironment       = "VERCEL_SCHEDULE_BASE_URL"
	devAPIVersionEnvironment = "VERCEL_SCHEDULE_DEV_API_VERSION"
	devTokenEnvironment      = "VERCEL_SCHEDULE_TOKEN"  // #nosec G101 -- not a credential
	oidcTokenEnvironment     = "VERCEL_OIDC_TOKEN"      // #nosec G101 -- not a credential
	oidcTokenFileEnvironment = "VERCEL_OIDC_TOKEN_FILE" // #nosec G101 -- not a credential
	oidcTokenHeader          = "X-Vercel-Oidc-Token"    // #nosec G101 -- not a credential
	requestSourceHeader      = "X-Vss-Client"
	supportedDevAPIVersion   = "1"
	maximumErrorBodySize     = 64 << 10
)

var errNoToken = errors.New("schedules: no Vercel OIDC token: " + oidcTokenFileEnvironment + " and " + oidcTokenEnvironment + " are not set. Use NewFromRequest in a Vercel Function, run `vercel env pull` locally, or set ClientOptions.Token")

// Client calls the Vercel Schedules API.
type Client struct {
	baseURL    string
	token      func(context.Context) (string, error)
	httpClient *http.Client
}

// ClientOptions configures a Client.
type ClientOptions struct {
	// HTTPClient sends every request, so an application can own timeouts and
	// instrumentation. It defaults to http.DefaultClient.
	HTTPClient *http.Client
	// BaseURL overrides the Schedules API endpoint. It defaults to
	// VERCEL_SCHEDULE_BASE_URL, then to the public endpoint.
	BaseURL string
	// Token is sent as the bearer token of every request, instead of the
	// credential the constructor would find. It is fixed for the life of the
	// client, so it suits tests more than a Vercel OIDC token, which expires.
	Token string
}

// New creates a client that authenticates with the Vercel OIDC token in the
// environment. It needs no configuration in a schedule command, a daemon, or a
// build, and locally after vercel env pull.
//
// It reads the token for every request, because the platform refreshes it in
// place: from the file VERCEL_OIDC_TOKEN_FILE names when it is set, as in
// @vercel/oidc, and otherwise from VERCEL_OIDC_TOKEN.
//
// A Vercel Function gets its token with each request instead, so New fails
// there unless the platform sets VERCEL_OIDC_TOKEN_FILE. Use NewFromRequest.
//
// Under vercel dev, which serves a local Schedules API and advertises it in
// VERCEL_SCHEDULE_BASE_URL, requests to that API send VERCEL_SCHEDULE_TOKEN
// instead.
func New(options *ClientOptions) (*Client, error) {
	client, err := newClient(options)
	if err != nil {
		return nil, err
	}
	if client.token != nil {
		return client, nil
	}

	client.token, err = environmentToken(client.baseURL)
	if err != nil {
		return nil, err
	}

	return client, nil
}

// NewFromRequest creates a client that authenticates with the Vercel OIDC
// token of an incoming request.
//
// A Vercel Function receives the token in the x-vercel-oidc-token request
// header, which is read once here, so create a client for every request.
// Without that header, as in local development, it reads the environment like
// New.
func NewFromRequest(r *http.Request, options *ClientOptions) (*Client, error) {
	if r == nil {
		return nil, newValidationError("r", "schedules: request is required")
	}

	client, err := newClient(options)
	if err != nil {
		return nil, err
	}
	if client.token != nil {
		return client, nil
	}

	token := strings.TrimSpace(r.Header.Get(oidcTokenHeader))
	if token != "" && !isLocalAPI(client.baseURL) {
		client.token = staticToken(token)

		return client, nil
	}

	client.token, err = environmentToken(client.baseURL)
	if err != nil {
		return nil, err
	}

	return client, nil
}

func newClient(options *ClientOptions) (*Client, error) {
	value := optionsValue(options)

	baseURL, parameter := value.BaseURL, "ClientOptions.BaseURL"
	if baseURL == "" {
		baseURL, parameter = os.Getenv(baseURLEnvironment), baseURLEnvironment
	}
	baseURL, err := validateBaseURL(baseURL, parameter)
	if err != nil {
		return nil, err
	}

	httpClient := value.HTTPClient
	if httpClient == nil {
		httpClient = http.DefaultClient
	}

	client := &Client{baseURL: baseURL, httpClient: httpClient}
	token := strings.TrimSpace(value.Token)
	if token != "" {
		client.token = staticToken(token)
	}

	return client, nil
}

func validateBaseURL(baseURL string, parameter string) (string, error) {
	baseURL = strings.TrimRight(baseURL, "/")
	if baseURL == "" {
		return defaultBaseURL, nil
	}

	parsed, err := url.Parse(baseURL)
	switch {
	case err != nil:
		return "", newValidationError(parameter, fmt.Sprintf("schedules: parse %s: %v", parameter, err))
	case parsed.Scheme != "http" && parsed.Scheme != "https", parsed.Host == "":
		return "", newValidationError(parameter, "schedules: "+parameter+" must be an absolute http or https URL")
	case parsed.RawQuery != "" || parsed.Fragment != "":
		return "", newValidationError(parameter, "schedules: "+parameter+" cannot contain a query or fragment")
	}

	return baseURL, nil
}

// isLocalAPI reports whether baseURL is the local Schedules API vercel dev
// advertises. A deployment never uses it, even when it inherits the variables.
func isLocalAPI(baseURL string) bool {
	advertised := strings.TrimRight(os.Getenv(baseURLEnvironment), "/")

	return os.Getenv(devAPIVersionEnvironment) != "" &&
		os.Getenv("VERCEL_DEPLOYMENT_ID") == "" &&
		advertised != "" &&
		baseURL == advertised
}

func environmentToken(baseURL string) (func(context.Context) (string, error), error) {
	if isLocalAPI(baseURL) {
		version := os.Getenv(devAPIVersionEnvironment)
		if version != supportedDevAPIVersion {
			return nil, newValidationError(devAPIVersionEnvironment, fmt.Sprintf("schedules: unsupported %s %q: this SDK supports local Schedules API version %q", devAPIVersionEnvironment, version, supportedDevAPIVersion))
		}
		token := strings.TrimSpace(os.Getenv(devTokenEnvironment))
		if token == "" {
			return nil, newValidationError(devTokenEnvironment, "schedules: the local Schedules API requires "+devTokenEnvironment+" or ClientOptions.Token")
		}

		return staticToken(token), nil
	}

	if os.Getenv(oidcTokenFileEnvironment) == "" && strings.TrimSpace(os.Getenv(oidcTokenEnvironment)) == "" {
		return nil, errNoToken
	}

	return environmentOIDCToken, nil
}

func environmentOIDCToken(context.Context) (string, error) {
	path := os.Getenv(oidcTokenFileEnvironment)
	if path == "" {
		token := strings.TrimSpace(os.Getenv(oidcTokenEnvironment))
		if token == "" {
			return "", errNoToken
		}

		return token, nil
	}

	// #nosec G304 G703 -- the path comes from the environment, which is as trusted as the token it names
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("schedules: read %s: %w", oidcTokenFileEnvironment, err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", errors.New("schedules: " + oidcTokenFileEnvironment + " names an empty file: " + path)
	}

	return token, nil
}

func staticToken(token string) func(context.Context) (string, error) {
	return func(context.Context) (string, error) { return token, nil }
}

// do sends one request and decodes a successful response into output, when
// output is not nil.
func (c *Client) do(ctx context.Context, method string, path string, query url.Values, body any, output any) error {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("schedules: encode request: %w", err)
		}
		reader = bytes.NewReader(data)
	}

	token, err := c.token(ctx)
	if err != nil {
		return err
	}

	endpoint := c.baseURL + path
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return fmt.Errorf("schedules: create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set(requestSourceHeader, "sdk")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	res, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("schedules: %w", err)
	}
	//nolint:errcheck // The response has been consumed before this returns
	defer res.Body.Close()

	if res.StatusCode < http.StatusOK || res.StatusCode >= http.StatusMultipleChoices {
		return responseError(res)
	}
	if output == nil || res.StatusCode == http.StatusNoContent {
		return nil
	}

	err = json.NewDecoder(res.Body).Decode(output)
	if err != nil {
		return fmt.Errorf("schedules: decode response: %w", err)
	}

	return nil
}

func optionsValue[T any](options *T) T {
	if options == nil {
		var zero T
		return zero
	}

	return *options
}
