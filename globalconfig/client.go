package globalconfig

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// Client reads a Global Config. It is safe for concurrent use.
type Client struct{ state *clientState }

type clientState struct {
	base             string
	nativeID         string
	version          string
	token            string
	environment      string
	httpClient       http.Client
	stale            time.Duration
	development      bool
	developmentState developmentState
	cache            responseCache
	managed          *managedState
}

// ClientOptions configures a client. Zero values select the defaults.
type ClientOptions struct {
	HTTPClient              *http.Client
	StaleIfError            time.Duration
	DisableDevelopmentCache bool
}

// ValidationError identifies invalid input without exposing its value.
type ValidationError struct{ Field string }

func (e *ValidationError) Error() string { return "globalconfig: invalid " + e.Field }

// ErrNotFound indicates a missing item.
var ErrNotFound = errors.New("globalconfig: item not found")

// APIError reports a non-success HTTP status without the response body.
type APIError struct {
	Operation  string
	StatusCode int
}

func (e *APIError) Error() string {
	return fmt.Sprintf("globalconfig: %s: HTTP status %d", e.Operation, e.StatusCode)
}

// NewFromEnv constructs a client from GLOBAL_CONFIG, or EDGE_CONFIG if absent.
// In a Vercel-controlled runtime, native bindings can use managed snapshots when
// the outer handler is wrapped with functions.Handler and receives trusted
// platform owner and version metadata. Without that integration reads use HTTP.
// Do not use this optimization where request metadata can be forged.
func NewFromEnv(options *ClientOptions) (*Client, error) {
	connection, ok := os.LookupEnv("GLOBAL_CONFIG")
	if !ok {
		connection = os.Getenv("EDGE_CONFIG")
	}
	client, err := NewFromConnectionString(connection, options)
	if err != nil {
		return nil, err
	}
	if os.Getenv("VERCEL") == "1" && !client.state.development && validSnapshotID(client.state.nativeID) {
		client.state.managed = newManagedState(client.state.nativeID, os.Getenv("VERCEL_TEAM_ID"), os.Getenv("VERCEL_SNAPSHOTS_DIR"))
	}
	return client, nil
}

// NewFromConnectionString constructs a client using a connection string.
func NewFromConnectionString(connection string, options *ClientOptions) (*Client, error) {
	base, version, token, nativeID, err := parseConnection(connection)
	if err != nil {
		return nil, err
	}
	var opts ClientOptions
	if options != nil {
		opts = *options
	}
	if opts.StaleIfError > 0 && opts.StaleIfError%time.Second != 0 {
		return nil, &ValidationError{Field: "ClientOptions.StaleIfError"}
	}
	stale := opts.StaleIfError
	if stale == 0 {
		stale = 7 * 24 * time.Hour
	}
	hc := http.Client{}
	if opts.HTTPClient != nil {
		hc = *opts.HTTPClient
	}
	if hc.Timeout <= 0 {
		hc.Timeout = 30 * time.Second
	}
	hc.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	environment := os.Getenv("VERCEL_ENV")
	if !validHeader(environment, true) {
		return nil, &ValidationError{Field: "VERCEL_ENV"}
	}
	disable, present := os.LookupEnv("GLOBAL_CONFIG_DISABLE_DEVELOPMENT_SWR")
	if !present {
		disable = os.Getenv("EDGE_CONFIG_DISABLE_DEVELOPMENT_SWR")
	}
	return &Client{state: &clientState{
		base: base, nativeID: nativeID, version: version, token: token, environment: environment,
		httpClient: hc, stale: stale,
		development: os.Getenv("NODE_ENV") == "development" && !opts.DisableDevelopmentCache && disable != "1",
	}}, nil
}

func validHeader(s string, empty bool) bool {
	if s == "" {
		return empty
	}
	for _, r := range s {
		if r <= ' ' || r == 127 || r > 126 {
			return false
		}
	}
	return true
}

func parseConnection(raw string) (base, version, token, nativeID string, err error) {
	invalid := func() (string, string, string, string, error) {
		return "", "", "", "", &ValidationError{Field: "connection string"}
	}
	if after, ok := strings.CutPrefix(raw, "edge-config:"); ok {
		v, e := url.ParseQuery(after)
		if e != nil || len(v["id"]) != 1 || len(v["token"]) != 1 || v.Get("id") == "" || !validHeader(v.Get("token"), false) {
			return invalid()
		}
		id := v.Get("id")
		if strings.ContainsAny(id, "/?#\\") || id == "." || id == ".." {
			return invalid()
		}
		return "https://edge-config.vercel.com/" + url.PathEscape(id), "1", v.Get("token"), id, nil
	}
	u, e := url.Parse(raw)
	if e != nil || u == nil || u.Opaque != "" || u.User != nil || u.Host == "" || u.Hostname() == "" || u.Fragment != "" || (u.Scheme != "https" && u.Scheme != "http") {
		return invalid()
	}
	lowerPath := strings.ToLower(u.EscapedPath())
	if strings.Contains(lowerPath, "%2f") || strings.Contains(lowerPath, "%5c") || strings.Contains(u.Path, "\\") {
		return invalid()
	}
	for part := range strings.SplitSeq(u.Path, "/") {
		if part == "." || part == ".." {
			return invalid()
		}
	}
	host := strings.ToLower(u.Hostname())
	native := host == "global-config.vercel.com" || host == "edge-config.vercel.com"
	if native && (u.Scheme != "https" || (u.Port() != "" && u.Port() != "443")) {
		return invalid()
	}
	if u.Scheme == "http" {
		ip := net.ParseIP(host)
		if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return invalid()
		}
	}
	q, e := url.ParseQuery(u.RawQuery)
	if e != nil || len(q["token"]) != 1 || len(q["id"]) > 1 || len(q["version"]) > 1 || !validHeader(q.Get("token"), false) {
		return invalid()
	}
	token = q.Get("token")
	version = q.Get("version")
	if version == "" {
		version = "1"
	}
	if !validHeader(version, false) {
		return invalid()
	}
	parts := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
	first := parts[0]
	id := q.Get("id")
	if id == "" || strings.HasPrefix(u.Path, "/ecfg_") {
		id = first
	}
	if id == "" || strings.ContainsAny(id, "/?#\\") || id == "." || id == ".." {
		return invalid()
	}
	if native {
		if !strings.HasPrefix(first, "ecfg") {
			return invalid()
		}
		return "https://" + host + "/" + url.PathEscape(first), "1", token, first, nil
	}
	u.RawQuery = ""
	u.ForceQuery = false
	if u.Path == "" {
		u.Path = "/"
	}
	return u.String(), version, token, "", nil
}

// String avoids exposing connection details when formatting a client.
func (c *Client) String() string { return "globalconfig.Client" }

// GoString avoids exposing connection details with %#v.
func (c *Client) GoString() string { return "globalconfig.Client{}" }
