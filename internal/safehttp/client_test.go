package safehttp

import (
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var publicIP = netip.MustParseAddr("8.8.8.8")

func transportFor(t *testing.T, c *http.Client) *policyTransport {
	t.Helper()
	tr, ok := c.Transport.(*policyTransport)
	if !ok {
		t.Fatalf("unexpected transport %T", c.Transport)
	}
	return tr
}

// Keep net/http on both sides of the wire. Only route the validated numeric
// dial to the fixture; HTTPS still verifies the name against its certificate.
func fixture(t *testing.T, c *http.Client, secure bool, h http.HandlerFunc) *atomic.Int32 {
	t.Helper()
	tr := transportFor(t, c)
	var s *httptest.Server
	if secure {
		s = httptest.NewTLSServer(h)
		roots := x509.NewCertPool()
		roots.AddCert(s.Certificate())
		tr.base.TLSClientConfig = &tls.Config{RootCAs: roots}
	} else {
		s = httptest.NewServer(h)
	}
	t.Cleanup(s.Close)
	t.Cleanup(c.CloseIdleConnections)
	tr.resolve = func(context.Context, string) ([]netip.Addr, error) { return []netip.Addr{publicIP}, nil }
	var dials atomic.Int32
	tr.dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		dials.Add(1)
		if addr != "8.8.8.8:80" && addr != "8.8.8.8:443" && addr != "8.8.8.8:8443" {
			return nil, fmt.Errorf("unexpected dial %q", addr)
		}
		return (&net.Dialer{}).DialContext(ctx, network, s.Listener.Addr().String())
	}
	return &dials
}

func request(t *testing.T, method, target string, body io.Reader) *http.Request {
	t.Helper()
	r, err := http.NewRequestWithContext(t.Context(), method, target, body)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func checkResponse(t *testing.T, resp *http.Response, err error, status int, want string) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != status || string(b) != want || err != nil {
		t.Fatalf("got %d %q, %v; want %d %q", resp.StatusCode, b, err, status, want)
	}
}

func TestCancelBlockedDial(t *testing.T) {
	c := NewClient(nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started, exited := make(chan struct{}), make(chan struct{})
	transportFor(t, c).dial = func(dialCtx context.Context, _, _ string) (net.Conn, error) {
		close(started)
		defer close(exited)
		select {
		case <-dialCtx.Done():
			return nil, fmt.Errorf("dial: %w", dialCtx.Err())
		case <-t.Context().Done():
			return nil, errors.New("dial not canceled")
		}
	}
	req := request(t, http.MethodGet, "http://8.8.8.8/", nil).WithContext(ctx)
	result := make(chan error, 1)
	go func() {
		resp, err := c.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		result <- err
	}()
	deadline := time.After(5 * time.Second)
	select {
	case <-started:
		cancel()
	case err := <-result:
		t.Fatalf("request returned before dial: %v", err)
	case <-deadline:
		t.Fatal("dial never started")
	}
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("request: %v", err)
		}
	case <-deadline:
		t.Fatal("request did not return")
	}
	select {
	case <-exited:
	case <-deadline:
		t.Fatal("dial still blocked after request cancellation")
	}
}

func TestTLSHostnameVerification(t *testing.T) {
	c := NewClient(nil)
	fixture(t, c, true, func(http.ResponseWriter, *http.Request) { t.Error("request reached handler despite hostname mismatch") })
	resp, err := c.Do(request(t, http.MethodGet, "https://wrong.test/", nil))
	if err == nil {
		_ = resp.Body.Close()
	}
	var verification *tls.CertificateVerificationError
	var mismatch x509.HostnameError
	if !errors.As(err, &verification) || !errors.As(err, &mismatch) || mismatch.Host != "wrong.test" {
		t.Fatalf("expected TLS hostname verification error, got %v", err)
	}
}

func TestDefaults(t *testing.T) {
	for _, name := range []string{"Do", "nil", "zero"} {
		t.Run(name, func(t *testing.T) {
			c, send := defaultClient, Do
			if name == "Do" {
				// Keep this test sequential: Do shares these hooks across calls.
				tr := transportFor(t, c)
				resolve, dial := tr.resolve, tr.dial
				t.Cleanup(func() { tr.resolve, tr.dial = resolve, dial })
			} else {
				var opts *ClientOptions
				if name == "zero" {
					opts = &ClientOptions{}
				}
				c = NewClient(opts)
				send = c.Do
			}
			if c.Timeout != 10*time.Second {
				t.Fatalf("timeout %v", c.Timeout)
			}
			var hits atomic.Int32
			fixture(t, c, false, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/loop" {
					hits.Add(1)
					http.Redirect(w, r, "/loop", http.StatusFound)
					return
				}
				_, _ = io.WriteString(w, strings.Repeat("a", (10<<20)+1))
			})
			resp, err := send(request(t, http.MethodGet, "http://example.com/", nil))
			if err != nil {
				t.Fatal(err)
			}
			n, err := io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if n != 10<<20 || !errors.Is(err, ErrResponseTooLarge) {
				t.Fatalf("read %d, %v", n, err)
			}
			resp, err = send(request(t, http.MethodGet, "http://example.com/loop", nil))
			if err == nil {
				_ = resp.Body.Close()
			}
			if !errors.Is(err, ErrTooManyRedirects) || hits.Load() != 6 {
				t.Fatalf("%d requests: %v", hits.Load(), err)
			}
		})
	}
}

func TestRejectedBeforeNetwork(t *testing.T) {
	reject := func(t *testing.T, opts *ClientOptions, r *http.Request, want error) {
		t.Helper()
		c := NewClient(opts)
		tr := transportFor(t, c)
		tr.resolve = func(context.Context, string) ([]netip.Addr, error) {
			t.Error("unexpected resolution")
			return nil, ErrBlocked
		}
		tr.dial = func(context.Context, string, string) (net.Conn, error) {
			t.Error("unexpected dial")
			return nil, ErrBlocked
		}
		body := &trackedBody{Reader: strings.NewReader("x")}
		r.Body = body
		resp, err := c.Do(r)
		if err == nil {
			_ = resp.Body.Close()
		}
		if !errors.Is(err, want) || !body.closed.Load() {
			t.Errorf("%s: %v, body closed=%v; want %v", r.URL, err, body.closed.Load(), want)
		}
	}
	const target = "http://example.com/"
	for name, o := range map[string]ClientOptions{"timeout": {Timeout: -1}, "bytes": {MaxResponseBytes: -1}, "redirects": {MaxRedirects: -1, DisableRedirects: true}} {
		t.Run(name, func(t *testing.T) { reject(t, &o, request(t, http.MethodGet, target, nil), ErrInvalidOptions) })
	}
	for _, entry := range []string{"", "*.example.com", "example.com:80", "https://example.com", "a..b", "a-.b", " x.org", "é.org", "fe80::1%en0", "[::1]"} {
		t.Run("invalid-host/"+entry, func(t *testing.T) {
			reject(t, &ClientOptions{AllowedHosts: []string{"example.com", entry}}, request(t, http.MethodGet, target, nil), ErrInvalidOptions)
		})
	}
	for _, host := range []string{"localhost", "x.localhost.", "internal", "127.0.0.1", "[::ffff:10.0.0.1]", "169.254.169.254", "100.64.0.1", "192.0.0.9", "198.18.0.1", "203.0.113.2", "224.0.0.1", "[2001:db8::1]", "[2002:808:808::]", "[64:ff9b::808:808]", "[fc00::1]", "[fe80::1]", "example.com:0", "example.com:65536", "user@example.com"} {
		t.Run(host, func(t *testing.T) { reject(t, nil, request(t, http.MethodGet, "http://"+host, nil), ErrBlocked) })
	}
	for _, hosts := range [][]string{{}, {"ample.com"}, {"other.test"}} {
		t.Run(fmt.Sprint("allowed/", hosts), func(t *testing.T) {
			reject(t, &ClientOptions{AllowedHosts: hosts}, request(t, http.MethodGet, target, nil), ErrBlocked)
		})
	}
	for name, edit := range map[string]func(*http.Request){
		"connect":        func(r *http.Request) { r.Method = http.MethodConnect },
		"opaque":         func(r *http.Request) { r.URL.Opaque = "//example.com" },
		"scheme":         func(r *http.Request) { r.URL.Scheme = "ftp" },
		"trailer":        func(r *http.Request) { r.Trailer = http.Header{"X-End": {"x"}} },
		"upgrade":        func(r *http.Request) { r.Header["uPgrade"] = []string{"h2c"} },
		"cleartext-auth": func(r *http.Request) { r.Header["aUthorization"] = []string{"secret"} },
		"unlisted-auth":  func(r *http.Request) { r.URL.Scheme = "https"; r.Header.Set("Authorization", "secret") },
	} {
		t.Run(name, func(t *testing.T) {
			r := request(t, http.MethodGet, target, nil)
			edit(r)
			reject(t, nil, r, ErrBlocked)
		})
	}
}

type trackedBody struct {
	io.Reader

	closed atomic.Bool
}

func (b *trackedBody) Close() error { b.closed.Store(true); return nil }

func TestRevalidatePooledRequests(t *testing.T) {
	c := NewClient(nil)
	var hits atomic.Int32
	dials := fixture(t, c, false, func(w http.ResponseWriter, _ *http.Request) { hits.Add(1); _, _ = fmt.Fprint(w, "ok") })
	dnsErr := &net.DNSError{Name: "example.com", Err: "incomplete"}
	for i, tc := range []struct {
		ips             []netip.Addr
		lookupErr, want error
	}{
		{[]netip.Addr{publicIP}, nil, nil},
		{[]netip.Addr{publicIP}, nil, nil},
		{[]netip.Addr{publicIP, netip.MustParseAddr("::ffff:127.0.0.1")}, nil, ErrBlocked},
		{nil, nil, ErrBlocked},
		{[]netip.Addr{publicIP}, dnsErr, dnsErr},
	} {
		transportFor(t, c).resolve = func(_ context.Context, host string) ([]netip.Addr, error) {
			if host != "example.com." {
				t.Errorf("lookup not absolute: %q", host)
			}
			return tc.ips, tc.lookupErr
		}
		resp, err := c.Do(request(t, http.MethodGet, "http://example.com/", nil))
		if tc.want == nil {
			checkResponse(t, resp, err, 200, "ok")
		} else if !errors.Is(err, tc.want) {
			t.Fatalf("case %d: %v", i, err)
		}
	}
	if hits.Load() != 2 || dials.Load() != 1 {
		t.Fatalf("hits=%d dials=%d", hits.Load(), dials.Load())
	}
}

func TestIndependentPools(t *testing.T) {
	a, b := NewClient(nil), NewClient(nil)
	serve := func(name string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, name) }
	}
	dials := fixture(t, a, false, serve("a"))
	fixture(t, b, false, serve("b"))
	get := func(c *http.Client, want string) {
		t.Helper()
		resp, err := c.Do(request(t, http.MethodGet, "http://example.com", nil))
		checkResponse(t, resp, err, 200, want)
	}
	get(a, "a")
	get(b, "b")
	a.CloseIdleConnections()
	get(a, "a")
	if dials.Load() != 2 {
		t.Errorf("after closing idle connections: %d dials", dials.Load())
	}
}

func TestWireAndSnapshot(t *testing.T) {
	t.Parallel()
	opts := &ClientOptions{AllowedHosts: []string{"ExAmPle.COM."}, MaxResponseBytes: 2}
	c := NewClient(opts)
	opts.AllowedHosts[0] = "other.test"
	opts.MaxResponseBytes = 1
	fixture(t, c, false, func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "api.example.com" || r.RequestURI != "/a%2Fb?q=%20" || !reflect.DeepEqual(r.Header.Values("Accept"), []string{"a", "b"}) || r.UserAgent() != "test" {
			t.Errorf("unexpected wire request: %v", r)
		}
		for _, key := range []string{"Cookie", "Referer", "X-Extra", "Proxy-Authorization"} {
			if r.Header.Get(key) != "" {
				t.Errorf("leaked %s", key)
			}
		}
		_, _ = fmt.Fprint(w, "ok")
	})
	for range 12 {
		t.Run("reuse", func(t *testing.T) {
			t.Parallel()
			r := request(t, http.MethodGet, "http://api.example.com/a%2Fb?q=%20", nil)
			r.Host = "override.test"
			r.Header = http.Header{"aCCept": {"a", "b"}, "User-Agent": {"test"}, "Cookie": {"x=y"}, "Referer": {"secret"}, "X-Extra": {"x"}, "Proxy-Authorization": {"secret"}}
			before := r.Clone(r.Context())
			resp, err := c.Do(r)
			checkResponse(t, resp, err, 200, "ok")
			if !reflect.DeepEqual(r.Header, before.Header) || r.Host != before.Host || *r.URL != *before.URL {
				t.Error("caller metadata changed")
			}
		})
	}
}

func TestStreamingLimits(t *testing.T) {
	c := NewClient(&ClientOptions{MaxResponseBytes: 3})
	fixture(t, c, false, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cancel":
			flushErr := http.NewResponseController(w).Flush()
			if flushErr != nil {
				t.Error(flushErr)
				return
			}
			<-r.Context().Done()
			return
		case "/short":
			w.Header().Set("Content-Length", "4")
			_, _ = fmt.Fprint(w, "abc")
			return
		}
		w.Header().Set("Content-Encoding", "gzip")
		w.WriteHeader(http.StatusForbidden)
		z := gzip.NewWriter(w)
		_, _ = fmt.Fprint(z, r.URL.Path[1:])
		_ = z.Close()
	})
	for path, want := range map[string]error{"abc": nil, "abcd": ErrResponseTooLarge, "short": io.ErrUnexpectedEOF} {
		resp, err := c.Do(request(t, http.MethodGet, "http://example.com/"+path, nil))
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if string(b) != "abc" || !errors.Is(err, want) {
			t.Errorf("%s: %q %v", path, b, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resp, err := c.Do(request(t, http.MethodGet, "http://example.com/cancel", nil).WithContext(ctx))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	cancel()
	_, err = io.ReadAll(resp.Body)
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
