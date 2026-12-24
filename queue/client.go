package queue

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

const (
	queueTokenEnv  = "VERCEL_QUEUE_TOKEN"     // #nosec G101 -- environment variable name
	oidcTokenEnv   = "VERCEL_OIDC_TOKEN"      // #nosec G101 -- environment variable name
	oidcFileEnv    = "VERCEL_OIDC_TOKEN_FILE" // #nosec G101 -- environment variable name
	oidcHeader     = "X-Vercel-Oidc-Token"    // #nosec G101 -- header name
	queueURLEnv    = "VERCEL_QUEUE_BASE_URL"
	userAgent      = "vercel-go/queue"
	deploymentEnv  = "VERCEL_DEPLOYMENT_ID"
	octetStream    = "application/octet-stream"
	jsonContent    = "application/json"
	multipartMixed = "multipart/mixed"
)

// DeploymentMode controls whether requests carry a deployment ID.
type DeploymentMode int

const (
	// DeploymentDefault uses ClientOptions.DeploymentID or VERCEL_DEPLOYMENT_ID when set.
	DeploymentDefault DeploymentMode = iota
	// DeploymentUnpinned omits the deployment ID.
	DeploymentUnpinned
)

// Routing controls how Queues selects the target deployment.
type Routing string

const (
	// RoutingDefault follows the active deployment when a deployment ID is set.
	RoutingDefault Routing = ""
	// RoutingFollow follows the active deployment.
	RoutingFollow Routing = "follow"
	// RoutingPin targets the specified deployment.
	RoutingPin Routing = "pin"
)

// ClientOptions configures a Queues client. Use nil or the zero value for defaults.
type ClientOptions struct {
	// Region defaults to VERCEL_REGION, then iad1. Poll requires an explicit Region.
	Region string
	// BaseURL overrides the regional endpoint. It may contain a {region} placeholder.
	BaseURL string
	// ResolveBaseURL overrides the regional endpoint. It must be safe for concurrent calls.
	ResolveBaseURL func(region string) string
	DeploymentID   string
	DeploymentMode DeploymentMode
	Routing        Routing
	// Headers adds application headers. It cannot override authentication or protocol headers.
	Headers http.Header
	// HTTPClient is copied on construction. Queue requests do not follow redirects.
	HTTPClient *http.Client
}

// Client publishes and consumes messages. It is safe for concurrent use.
type Client struct {
	region             string
	explicitRegion     bool
	baseURL            string
	resolveBaseURL     func(string) string
	localURL           string
	localToken         string
	token              string
	deploymentID       string
	routing            Routing
	routingSource      string
	explicitlyUnpinned bool
	headers            http.Header
	httpClient         *http.Client
}

type requestTokenKey struct{}

var regionPattern = regexp.MustCompile(`^[a-z]{2,5}[0-9]{1,2}$`)

// New uses Vercel OIDC or the local broker configured by vercel dev. It resolves
// credentials on each request, so it can be called before credentials are available.
func New(options *ClientOptions) (*Client, error) { return newClient("", options) }

// NewFromRequest uses the X-Vercel-Oidc-Token header on a trusted Vercel request,
// falling back to normal credential discovery when the header is absent.
func NewFromRequest(r *http.Request, options *ClientOptions) (*Client, error) {
	if r == nil {
		return nil, invalid("r", "must not be nil")
	}
	return newClient(strings.TrimSpace(r.Header.Get(oidcHeader)), options)
}

// NewFromToken uses a fixed bearer token for every request.
func NewFromToken(token string, options *ClientOptions) (*Client, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, invalid("token", "must not be empty")
	}
	return newClient(token, options)
}

func newClient(token string, options *ClientOptions) (*Client, error) {
	opts := ClientOptions{}
	if options != nil {
		opts = *options
	}
	if opts.DeploymentMode != DeploymentDefault && opts.DeploymentMode != DeploymentUnpinned {
		return nil, invalid("ClientOptions.DeploymentMode", "unknown mode")
	}
	if opts.DeploymentMode == DeploymentUnpinned && opts.DeploymentID != "" {
		return nil, invalid("ClientOptions.DeploymentID", "cannot be set in unpinned mode")
	}
	if opts.Routing != RoutingDefault && opts.Routing != RoutingFollow && opts.Routing != RoutingPin {
		return nil, invalid("ClientOptions.Routing", "must be follow or pin")
	}
	if opts.BaseURL != "" && opts.ResolveBaseURL != nil {
		return nil, invalid("ClientOptions.BaseURL", "cannot be combined with ResolveBaseURL")
	}
	region := opts.Region
	if region == "" {
		region = os.Getenv("VERCEL_REGION")
	}
	if region == "" {
		region = "iad1"
	}
	if !regionPattern.MatchString(region) {
		return nil, invalid("ClientOptions.Region", "must be a Vercel region code such as iad1")
	}
	c := &Client{region: region, explicitRegion: opts.Region != "", baseURL: opts.BaseURL, resolveBaseURL: opts.ResolveBaseURL, token: token, headers: opts.Headers.Clone()}
	envDeployment := os.Getenv(deploymentEnv)
	if envDeployment == "" {
		c.localURL = os.Getenv(queueURLEnv)
		c.localToken = strings.TrimSpace(os.Getenv(queueTokenEnv))
	}
	if opts.DeploymentMode == DeploymentDefault {
		c.deploymentID = opts.DeploymentID
		if c.deploymentID == "" {
			c.deploymentID = envDeployment
		}
	}
	c.explicitlyUnpinned = opts.DeploymentMode == DeploymentUnpinned
	c.routing, c.routingSource = opts.Routing, "explicit"
	if c.routing == RoutingDefault && c.deploymentID != "" {
		c.routing, c.routingSource = RoutingFollow, "default"
	}
	if c.routing == RoutingFollow && c.deploymentID == "" {
		return nil, invalid("ClientOptions.Routing", "follow requires a deployment ID")
	}
	httpClient := http.Client{Timeout: 30 * time.Second}
	if opts.HTTPClient != nil {
		httpClient = *opts.HTTPClient
	}
	// Redirects could pass local credentials and lease handles to a different endpoint.
	httpClient.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	c.httpClient = &httpClient
	_, _, err := c.endpoint(region)
	if err != nil {
		return nil, err
	}
	return c, nil
}

func (c *Client) endpoint(region string) (base string, local bool, err error) {
	var raw, field string
	switch {
	case c.resolveBaseURL != nil:
		raw, field = c.resolveBaseURL(region), "ClientOptions.ResolveBaseURL"
	case c.baseURL != "":
		raw, field = strings.ReplaceAll(c.baseURL, "{region}", region), "ClientOptions.BaseURL"
	case c.localURL != "":
		raw, field = c.localURL, queueURLEnv
	default:
		raw = "https://" + region + ".vercel-queue.com"
	}
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return "", false, invalid(field, "must be an absolute HTTP(S) URL without credentials, query, or fragment")
	}
	return strings.TrimRight(parsed.String(), "/"), field == queueURLEnv, nil
}

func (c *Client) credential(ctx context.Context, local bool) (string, error) {
	if c.token != "" {
		return c.token, nil
	}
	if token, ok := ctx.Value(requestTokenKey{}).(string); ok && token != "" {
		return token, nil
	}
	if local {
		if c.localToken == "" {
			return "", fmt.Errorf("%w: %s is not set for the local queue broker", ErrUnauthorized, queueTokenEnv)
		}
		return c.localToken, nil
	}
	if path := os.Getenv(oidcFileEnv); path != "" {
		// #nosec G304 G703 -- the platform supplies the token file path through the environment.
		data, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("%w: read %s: %w", ErrUnauthorized, oidcFileEnv, err)
		}
		token := strings.TrimSpace(string(data))
		if token == "" {
			return "", fmt.Errorf("%w: %s points to an empty file", ErrUnauthorized, oidcFileEnv)
		}
		return token, nil
	}
	if token := strings.TrimSpace(os.Getenv(oidcTokenEnv)); token != "" {
		return token, nil
	}
	return "", fmt.Errorf("%w: set %s or %s, or use a request or explicit token", ErrUnauthorized, oidcFileEnv, oidcTokenEnv)
}

type queueRequest struct {
	method      string
	region      string
	path        []string
	headers     http.Header
	body        io.Reader
	selectQueue bool
	byID        bool
}

func (c *Client) request(ctx context.Context, input queueRequest) (*http.Response, error) {
	region := input.region
	if region == "" {
		region = c.region
	}
	base, local, err := c.endpoint(region)
	if err != nil {
		return nil, err
	}
	token, err := c.credential(ctx, local)
	if err != nil {
		return nil, err
	}
	routing := RoutingDefault
	if !local && input.selectQueue {
		routing = c.routing
	}
	resp, err := c.requestFrom(ctx, input, base, token, local, routing)
	if !input.byID || routing == RoutingDefault || err == nil {
		return resp, err
	}
	var api *APIError
	if !errors.As(err, &api) {
		return nil, err
	}
	routingRejected := strings.HasPrefix(api.Code, "routing_")
	if !routingRejected && api.StatusCode != http.StatusNotFound {
		return nil, err
	}
	other := RoutingPin
	if routing == RoutingPin {
		if c.explicitlyUnpinned {
			return nil, err
		}
		other = RoutingFollow
	}
	resp, fallbackErr := c.requestFrom(ctx, input, base, token, local, other)
	if fallbackErr == nil || routingRejected {
		return resp, fallbackErr
	}
	// Preserve the original 404 unless the fallback found the message but
	// could not lease it.
	var fallbackAPI *APIError
	if errors.As(fallbackErr, &fallbackAPI) && !strings.HasPrefix(fallbackAPI.Code, "routing_") &&
		(fallbackAPI.StatusCode == http.StatusConflict || fallbackAPI.StatusCode == http.StatusGone) {
		return nil, fallbackErr
	}
	return nil, err
}

func (c *Client) requestFrom(ctx context.Context, input queueRequest, base, token string, local bool, routing Routing) (*http.Response, error) {
	var target strings.Builder
	target.WriteString(base + "/api/v3/topic")
	for _, segment := range input.path {
		target.WriteByte('/')
		target.WriteString(url.PathEscape(segment))
	}
	// #nosec G704 -- the endpoint is trusted client configuration or a validated region on the fixed Vercel domain; segments are escaped.
	req, err := http.NewRequestWithContext(ctx, input.method, target.String(), input.body)
	if err != nil {
		return nil, fmt.Errorf("build queue request: %w", err)
	}
	copyCustomHeaders(req.Header, c.headers)
	maps.Copy(req.Header, input.headers)
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Vqs-Client-Ts", time.Now().UTC().Format(time.RFC3339Nano))
	if !local {
		if c.deploymentID != "" {
			req.Header.Set("Vqs-Deployment-Id", c.deploymentID)
		}
		if routing != RoutingDefault {
			req.Header.Set("Vqs-Routing", string(routing))
			req.Header.Set("Vqs-Routing-Source", c.routingSource)
		}
	}
	// #nosec G704 -- the endpoint is trusted client configuration or a validated Vercel region; redirects are disabled.
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("send queue request: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer closeBody(resp.Body)
		return nil, apiError(resp, input.byID)
	}
	return resp, nil
}

func closeBody(body io.Closer) { _ = body.Close() }

func copyCustomHeaders(dst, src http.Header) {
	for key, values := range src {
		key = http.CanonicalHeaderKey(key)
		switch key {
		case "Authorization", "Content-Type", "Accept", "Content-Length", "Host", "Transfer-Encoding", oidcHeader:
			continue
		}
		if strings.HasPrefix(strings.ToLower(key), "vqs-") {
			continue
		}
		dst.Del(key)
		for _, value := range values {
			dst.Add(key, value)
		}
	}
}
