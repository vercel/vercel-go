package safehttp

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"time"
)

var (
	// ErrBlocked reports a request, destination, or transition rejected by policy.
	ErrBlocked = errors.New("safehttp: blocked by policy")
	// ErrInvalidOptions reports a client configuration that cannot send requests.
	ErrInvalidOptions = errors.New("safehttp: invalid client options")
	// ErrTooManyRedirects reports a redirect chain exceeding MaxRedirects.
	ErrTooManyRedirects = errors.New("safehttp: too many redirects")
	// ErrInvalidRedirect reports a missing, ambiguous, or malformed Location.
	ErrInvalidRedirect = errors.New("safehttp: invalid redirect")
	// ErrResponseTooLarge is returned when a read would exceed MaxResponseBytes.
	ErrResponseTooLarge = errors.New("safehttp: response too large")
)

// ClientOptions configures a client. Negative limits invalidate the client.
type ClientOptions struct {
	// Timeout covers redirects and reading the body. Zero uses 10 seconds.
	Timeout time.Duration
	// MaxResponseBytes applies after transparent decompression. Zero uses 10 MiB.
	MaxResponseBytes int64
	// MaxRedirects counts transitions. Zero allows five.
	MaxRedirects int
	// DisableRedirects returns the first response instead of following redirects.
	DisableRedirects bool
	// AllowedHosts restricts public destinations to bare ASCII DNS names (also
	// matching subdomains) or exact IPs. Nil allows any public host; an empty
	// non-nil slice denies all. A malformed entry invalidates the client.
	AllowedHosts []string
}

type policyTransport struct {
	base             *http.Transport
	invalid          bool
	allowed          []host
	maxResponseBytes int64
	maxRedirects     int
	skipRedirects    bool
	resolve          func(context.Context, string) ([]netip.Addr, error)
	dial             func(context.Context, string, string) (net.Conn, error)
}

// NewClient snapshots options and creates an independent connection pool.
// A nil options pointer selects all defaults. Invalid options make requests
// fail with ErrInvalidOptions before network access. The client is safe for
// concurrent reuse; replacing its configuration can bypass these protections.
func NewClient(options *ClientOptions) *http.Client {
	var opts ClientOptions
	if options != nil {
		opts = *options
	}
	t := &policyTransport{
		invalid:          opts.Timeout < 0 || opts.MaxResponseBytes < 0 || opts.MaxRedirects < 0,
		maxResponseBytes: opts.MaxResponseBytes,
		maxRedirects:     opts.MaxRedirects,
		skipRedirects:    opts.DisableRedirects,
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 10 * time.Second
	}
	if t.maxResponseBytes == 0 {
		t.maxResponseBytes = 10 << 20
	}
	if t.maxRedirects == 0 {
		t.maxRedirects = 5
	}
	if opts.AllowedHosts != nil {
		t.allowed = make([]host, len(opts.AllowedHosts))
		for i, entry := range opts.AllowedHosts {
			h, ok := parseHost(entry)
			if !ok {
				t.invalid = true
			}
			t.allowed[i] = h
		}
	}

	// Reject temporary failures in either address family instead of accepting
	// the other family's partial result.
	resolver := &net.Resolver{PreferGo: true, StrictErrors: true}
	t.resolve = func(ctx context.Context, name string) ([]netip.Addr, error) {
		return resolver.LookupNetIP(ctx, "ip", name)
	}
	t.dial = (&net.Dialer{Timeout: 30 * time.Second}).DialContext
	t.base = &http.Transport{
		DialContext:         t.dialValidated,
		ForceAttemptHTTP2:   true,
		MaxIdleConns:        100,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	return &http.Client{Transport: t, CheckRedirect: t.checkRedirect, Timeout: opts.Timeout}
}

func (t *policyTransport) CloseIdleConnections() {
	t.base.CloseIdleConnections()
}

var defaultClient = NewClient(nil)

// Do sends req using a shared client with the default options.
func Do(req *http.Request) (*http.Response, error) {
	//nolint:gosec,wrapcheck // G704: the policy transport validates every hop. Preserve net/http's *url.Error.
	return defaultClient.Do(req)
}
