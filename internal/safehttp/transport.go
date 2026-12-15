package safehttp

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

func (t *policyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	wire, err := t.prepare(req)
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	resp, err := t.base.RoundTrip(wire)
	if err != nil {
		return nil, err //nolint:wrapcheck // net/http.Client recognizes concrete transport errors.
	}
	err = t.checkResponse(resp)
	if err != nil {
		_ = resp.Body.Close()
		return nil, err
	}
	resp.Body = &limitedBody{
		Closer: resp.Body,
		reader: io.LimitedReader{R: resp.Body, N: t.maxResponseBytes},
	}
	return resp, nil
}

func (t *policyTransport) prepare(req *http.Request) (*http.Request, error) {
	if t.invalid {
		return nil, ErrInvalidOptions
	}
	ctx := req.Context()
	err := ctx.Err()
	if err != nil {
		return nil, err //nolint:wrapcheck // Preserve the timeout interface for url.Error.
	}
	if req.RequestURI != "" || strings.EqualFold(req.Method, http.MethodConnect) || len(req.Trailer) != 0 {
		return nil, ErrBlocked
	}
	o, err := parseOrigin(req.URL)
	if err != nil || !t.allows(o.host) {
		return nil, ErrBlocked
	}
	headers, err := filterHeaders(req.Header, o.scheme == "https" && t.allowed != nil)
	if err != nil {
		return nil, err
	}
	ips, err := t.addresses(ctx, o.host)
	if err != nil {
		return nil, err
	}
	approved := resolution{ctx, req.URL.Hostname(), o.port, ips}
	wire := req.WithContext(context.WithValue(ctx, resolutionKey{}, approved))
	u := *req.URL
	u.Scheme = o.scheme
	wire.URL, wire.Host, wire.Header = &u, u.Host, headers
	wire.TransferEncoding, wire.Trailer, wire.Close = nil, nil, false
	return wire, nil
}

func filterHeaders(src http.Header, allowAuth bool) (http.Header, error) {
	dst := make(http.Header)
	for name, values := range src {
		key := http.CanonicalHeaderKey(name)
		switch key {
		case "Upgrade", "Trailer":
			return nil, ErrBlocked
		case "Connection":
			for _, value := range values {
				for token := range strings.SplitSeq(value, ",") {
					if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
						return nil, ErrBlocked
					}
				}
			}
			continue
		case "Authorization":
			if !allowAuth {
				return nil, ErrBlocked
			}
		case "Accept", "Content-Type", "User-Agent":
		default:
			continue
		}
		dst[key] = append(dst[key], values...)
	}
	return dst, nil
}

func (t *policyTransport) addresses(ctx context.Context, h host) ([]netip.Addr, error) {
	answers := []netip.Addr{h.ip}
	if h.dns != "" {
		if !strings.Contains(h.dns, ".") || strings.HasSuffix(h.dns, ".localhost") {
			return nil, ErrBlocked
		}
		var err error
		answers, err = t.resolve(ctx, h.dns+".")
		if err != nil {
			return nil, err
		}
	}
	if len(answers) == 0 {
		return nil, ErrBlocked
	}
	ips := make([]netip.Addr, len(answers))
	for i, addr := range answers {
		ips[i] = addr.Unmap()
		if addr.Zone() != "" || !isPublicAddr(ips[i]) {
			return nil, ErrBlocked
		}
	}
	return ips, nil
}

// Transport retains context values but detaches cancellation while dialing.
// Bind each dial to the approved addresses and the original request lifetime.
type resolutionKey struct{}
type resolution struct {
	request    context.Context //nolint:containedctx // Per-request only; net/http detaches the dial context.
	host, port string
	ips        []netip.Addr
}

func (t *policyTransport) dialValidated(ctx context.Context, network, address string) (net.Conn, error) {
	r, ok := ctx.Value(resolutionKey{}).(resolution)
	host, port, err := net.SplitHostPort(address)
	if !ok || err != nil || host != r.host || strings.TrimLeft(port, "0") != r.port {
		return nil, ErrBlocked
	}
	dialCtx, cancel := context.WithCancel(r.request)
	defer cancel()
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	for i, ip := range r.ips {
		err = dialCtx.Err()
		if err != nil {
			return nil, err //nolint:wrapcheck // Preserve context deadline and cancellation errors.
		}
		// net.Dialer only shares the deadline when it resolves the name itself.
		// Dial numeric addresses to stay within the validated DNS answer.
		attempt := dialCtx
		var release context.CancelFunc
		if deadline, ok := dialCtx.Deadline(); ok && i+1 < len(r.ips) {
			remaining := time.Duration(len(r.ips) - i)
			attempt, release = context.WithTimeout(dialCtx, time.Until(deadline)/remaining)
		}
		var conn net.Conn
		//nolint:contextcheck // Inherit the original request's deadline, not just the detached dial context.
		conn, err = t.dial(attempt, network, net.JoinHostPort(ip.String(), r.port))
		if release != nil {
			release()
		}
		if err == nil {
			return conn, nil
		}
	}
	return nil, err
}
