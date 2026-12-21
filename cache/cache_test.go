package cache

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const testEndpoint = "https://cache.test/v1/suspense-cache/"

// mockTransport answers each request with the next handler. http.Client calls
// RoundTrip on the goroutine that sends the request, so handlers can use
// require as long as requests come from the goroutine of the test that
// created the transport, not from a subtest or another goroutine.
type mockTransport struct {
	t        *testing.T
	mu       sync.Mutex
	handlers []func(*http.Request) *http.Response
	calls    int
}

func (m *mockTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	m.t.Helper()

	// Like http.Transport, fail a request whose context is already done.
	err := req.Context().Err()
	if err != nil {
		return nil, fmt.Errorf("request context: %w", err)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	require.Less(m.t, m.calls, len(m.handlers), "unexpected request %s %s", req.Method, req.URL)

	handler := m.handlers[m.calls]
	m.calls++
	return handler(req), nil
}

func (m *mockTransport) assertDone() {
	m.t.Helper()

	m.mu.Lock()
	defer m.mu.Unlock()
	require.Equal(m.t, len(m.handlers), m.calls)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// setTestEnvironment configures New for testEndpoint with no runtime headers,
// and hides any Vercel OIDC token of the machine that runs the tests.
func setTestEnvironment(t *testing.T) {
	t.Helper()

	t.Setenv("RUNTIME_CACHE_ENDPOINT", testEndpoint)
	t.Setenv("RUNTIME_CACHE_HEADERS", "{}")
	t.Setenv("RUNTIME_CACHE_TIMEOUT", "")
	t.Setenv("RUNTIME_CACHE_DISABLE_BUILD_CACHE", "")
	t.Setenv("VERCEL_OIDC_TOKEN", "")
	t.Setenv("VERCEL_OIDC_TOKEN_FILE", "")
}

// newMockClient creates a client whose requests go to handlers, in order. A
// request beyond the last handler fails the test.
func newMockClient(t *testing.T, options *ClientOptions, handlers ...func(*http.Request) *http.Response) (*Client, *mockTransport) {
	t.Helper()

	setTestEnvironment(t)
	transport := &mockTransport{t: t, handlers: handlers}
	var opts ClientOptions
	if options != nil {
		opts = *options
	}
	opts.HTTPClient = &http.Client{Transport: transport}
	client, err := New(&opts)
	require.NoError(t, err)

	return client, transport
}

func mockResponse(statusCode int, body string, headers http.Header) *http.Response {
	if headers == nil {
		headers = http.Header{}
	}

	return &http.Response{
		StatusCode: statusCode,
		Status:     http.StatusText(statusCode),
		Header:     headers,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func freshHeaders() http.Header {
	return http.Header{"X-Vercel-Cache-State": {"fresh"}}
}

func TestProtocol(t *testing.T) {
	const itemPath = "/v1/suspense-cache/ns$2c70e12b7a0646f92279f427c7b38e7334d8e5389cff167a1dc30e73f826b683"
	client, transport := newMockClient(t, &ClientOptions{Namespace: "ns"},
		func(req *http.Request) *http.Response {
			require.Equal(t, http.MethodPost, req.Method)
			require.Equal(t, itemPath, req.URL.Path)
			require.Empty(t, req.Header.Get("Authorization"), "client supplied a credential in Hive mode")
			body, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			require.Equal(t, `{"value":42}`, string(body))
			for k, want := range map[string]string{"X-Vercel-Revalidate": "60", "X-Vercel-Cache-Tags": "a&b,c?d", "X-Vercel-Cache-Item-Name": "display", "Content-Type": "application/json"} {
				require.Equal(t, want, req.Header.Get(k), k)
			}
			return mockResponse(http.StatusOK, "", nil)
		},
		func(req *http.Request) *http.Response {
			require.Equal(t, http.MethodGet, req.Method)
			require.Equal(t, itemPath, req.URL.Path)
			require.Empty(t, req.Header.Get("Authorization"), "client supplied a credential in Hive mode")
			return mockResponse(http.StatusOK, `{"value":42}`, freshHeaders())
		},
		func(req *http.Request) *http.Response {
			require.Equal(t, http.MethodDelete, req.Method)
			require.Equal(t, itemPath, req.URL.Path)
			require.Empty(t, req.Header.Get("Authorization"), "client supplied a credential in Hive mode")
			return mockResponse(http.StatusOK, "", nil)
		},
		func(req *http.Request) *http.Response {
			require.Equal(t, http.MethodPost, req.Method)
			require.Equal(t, "/v1/suspense-cache/revalidate", req.URL.Path)
			require.Equal(t, "a&b,c?d", req.URL.Query().Get("tags"))
			require.Empty(t, req.Header.Get("Authorization"), "client supplied a credential in Hive mode")
			return mockResponse(http.StatusOK, "", nil)
		},
	)
	err := client.Set(t.Context(), "key", map[string]int{"value": 42}, &SetOptions{TTLSeconds: 60, Tags: []string{"a&b", "c?d"}, Name: "display"})
	require.NoError(t, err)
	result, err := client.Get(t.Context(), "key", nil)
	require.NoError(t, err)
	require.Equal(t, `{"value":42}`, string(result.Data))
	require.NoError(t, client.Delete(t.Context(), "key", nil))
	require.NoError(t, client.ExpireTag(t.Context(), []string{"a&b", "c?d"}, nil))
	transport.assertDone()
}

func TestGetStates(t *testing.T) {
	for _, tc := range []struct {
		name, state, body string
		status            int
		miss, fail        bool
	}{
		{"fresh", "fresh", `null`, 200, false, false},
		{"stale", "stale", `not json`, 200, true, false},
		{"expired", "expired", `null`, 200, true, false},
		{"no state", "", `null`, 200, true, false},
		{"missing", "", ``, 404, true, false},
		{"server error", "fresh", `secret`, 503, false, true},
		{"invalid JSON", "fresh", `bad`, 200, false, true},
		{"trailing JSON", "fresh", `{} {}`, 200, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, transport := newMockClient(t, nil, func(*http.Request) *http.Response {
				return mockResponse(tc.status, tc.body, http.Header{"X-Vercel-Cache-State": {tc.state}})
			})
			result, err := client.Get(t.Context(), "key", nil)
			switch {
			case tc.miss:
				require.ErrorIs(t, err, ErrNotFound)
			case tc.fail:
				require.Error(t, err)
				require.NotErrorIs(t, err, ErrNotFound)
			default:
				require.NoError(t, err)
				require.Equal(t, tc.body, string(result.Data))
			}
			if tc.status == http.StatusServiceUnavailable {
				var apiErr *APIError
				require.ErrorAs(t, err, &apiErr)
				require.Equal(t, http.StatusServiceUnavailable, apiErr.StatusCode)
				require.NotContains(t, err.Error(), "secret")
			}
			transport.assertDone()
		})
	}
}

func TestConfiguration(t *testing.T) {
	for _, tc := range []struct{ field, value string }{
		{"RUNTIME_CACHE_ENDPOINT", ""}, {"RUNTIME_CACHE_ENDPOINT", "ftp://cache.test"},
		{"RUNTIME_CACHE_ENDPOINT", "https://user:secret@cache.test"}, {"RUNTIME_CACHE_ENDPOINT", "https://cache.test?secret"},
		{"RUNTIME_CACHE_HEADERS", ""}, {"RUNTIME_CACHE_HEADERS", "null"}, {"RUNTIME_CACHE_HEADERS", "[]"},
		{"RUNTIME_CACHE_HEADERS", `{"a":null}`}, {"RUNTIME_CACHE_HEADERS", `{"a":1}`}, {"RUNTIME_CACHE_HEADERS", `{"a":"x\r\ny"}`},
		{"RUNTIME_CACHE_HEADERS", `{"bad name":"x"}`}, {"RUNTIME_CACHE_HEADERS", `{"A":"x","a":"y"}`},
		{"RUNTIME_CACHE_TIMEOUT", "0"}, {"RUNTIME_CACHE_TIMEOUT", "-1"}, {"RUNTIME_CACHE_TIMEOUT", "9223372036854775807"},
		{"RUNTIME_CACHE_DISABLE_BUILD_CACHE", "true"},
	} {
		t.Run(tc.field+tc.value, func(t *testing.T) {
			setTestEnvironment(t)
			t.Setenv(tc.field, tc.value)
			_, err := New(nil)
			var validation *ValidationError
			require.ErrorAs(t, err, &validation)
			require.Equal(t, tc.field, validation.Parameter)
			require.True(t, strings.HasPrefix(err.Error(), tc.field+" "), "message does not name the parameter: %s", err)
		})
	}
}

func TestHashAndEscaping(t *testing.T) {
	// Digests from @vercel/functions, as listed in vercel/vercel-py#569.
	for key, want := range map[string]string{
		"":              "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		"key":           "2c70e12b7a0646f92279f427c7b38e7334d8e5389cff167a1dc30e73f826b683",
		"🚀 emoji key 🔑": "51667eebfa1561b4d2babc81a5063ae2070794c5cea379a234c3e6ece68e3673",
	} {
		require.Equal(t, want, defaultKeyHash(key), "hash(%q)", key)
	}
	seen := make(map[string]struct{}, 100_000)
	for i := range 100_000 {
		seen[defaultKeyHash("key-"+strconv.Itoa(i))] = struct{}{}
	}
	require.Len(t, seen, 100_000)
	client, transport := newMockClient(t, &ClientOptions{KeyHashFunction: func(s string) string { return s }}, func(req *http.Request) *http.Response {
		require.Equal(t, "/v1/suspense-cache/a%2Fb%3Fc%23d", req.URL.EscapedPath())
		require.Empty(t, req.URL.RawQuery)
		return mockResponse(http.StatusOK, "", nil)
	})
	require.NoError(t, client.Delete(t.Context(), "a/b?c#d", nil))
	// "a\xed\xa0\x80b" encodes a lone surrogate. JS hashes one as U+FFFD, but it
	// is invalid UTF-8 in Go, so the client rejects it like any invalid key.
	for _, key := range []string{"", ".", "..", "revalidate", "\xff", "a\xed\xa0\x80b"} {
		var validation *ValidationError
		require.ErrorAs(t, client.Delete(t.Context(), key, nil), &validation, "accepted key %q", key)
	}
	transport.assertDone()
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

func TestCancellationAndBodyTimeout(t *testing.T) {
	client, transport := newMockClient(t, &ClientOptions{Timeout: 30 * time.Millisecond}, func(req *http.Request) *http.Response {
		// The body stalls until the request is canceled, so reading it runs
		// into the client's timeout.
		ctx := req.Context()
		response := mockResponse(http.StatusOK, "", freshHeaders())
		response.Body = io.NopCloser(readerFunc(func([]byte) (int, error) {
			<-ctx.Done()
			return 0, fmt.Errorf("reading body: %w", ctx.Err())
		}))
		return response
	})
	_, err := client.Get(t.Context(), "key", nil)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, client.Delete(ctx, "key", nil), context.Canceled)
	transport.assertDone()
}

func TestRedirectAndOptionsCopy(t *testing.T) {
	setTestEnvironment(t)
	// A followed redirect would be a second request, which fails the test.
	transport := &mockTransport{t: t, handlers: []func(*http.Request) *http.Response{
		func(req *http.Request) *http.Response {
			require.Contains(t, req.URL.Path, "before$", "options mutated")
			return mockResponse(http.StatusTemporaryRedirect, "", http.Header{"Location": {"https://elsewhere.test/"}})
		},
	}}
	original := &http.Client{Transport: transport}
	opts := &ClientOptions{HTTPClient: original, Namespace: "before"}
	client, err := New(opts)
	require.NoError(t, err)
	opts.Namespace = "after"
	require.Nil(t, original.CheckRedirect, "mutated caller's HTTP client")
	var apiErr *APIError
	require.ErrorAs(t, client.Delete(t.Context(), "key", nil), &apiErr)
	require.Equal(t, http.StatusTemporaryRedirect, apiErr.StatusCode)
	transport.assertDone()
}

func TestDefaultHTTPClient(t *testing.T) {
	setTestEnvironment(t)
	original := *http.DefaultClient
	t.Cleanup(func() { *http.DefaultClient = original })
	var used bool
	http.DefaultClient.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		used = true
		return mockResponse(http.StatusOK, "", nil), nil
	})
	client, err := New(nil)
	require.NoError(t, err)
	require.Nil(t, http.DefaultClient.CheckRedirect, "mutated http.DefaultClient")
	require.NoError(t, client.Delete(t.Context(), "key", nil))
	require.True(t, used, "did not use http.DefaultClient")
}

func TestUninitializedClient(t *testing.T) {
	var nilClient *Client
	for name, client := range map[string]*Client{"nil": nilClient, "zero": {}} {
		t.Run(name, func(t *testing.T) {
			_, err := client.Get(t.Context(), "key", nil)
			require.ErrorIs(t, err, errNotInitialized)
			require.ErrorContains(t, err, "New")
			require.ErrorIs(t, client.Set(t.Context(), "key", 1, nil), errNotInitialized)
			require.ErrorIs(t, client.Delete(t.Context(), "key", nil), errNotInitialized)
			require.ErrorIs(t, client.ExpireTag(t.Context(), []string{"tag"}, nil), errNotInitialized)
		})
	}
}

func TestConcurrentUseAndEnvironmentSnapshot(t *testing.T) {
	setTestEnvironment(t)
	// Requests come from several goroutines, so the transport makes no
	// assertions; the test goroutine checks the results.
	client, err := New(&ClientOptions{HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return mockResponse(http.StatusOK, `42`, freshHeaders()), nil
	})}})
	require.NoError(t, err)
	t.Setenv("RUNTIME_CACHE_ENDPOINT", "invalid")
	t.Setenv("RUNTIME_CACHE_HEADERS", "invalid")
	errs := make([]error, 10)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() {
			_, errs[i] = client.Get(t.Context(), "key", nil)
		})
	}
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
}

func TestInvalidSetAndTags(t *testing.T) {
	client, transport := newMockClient(t, nil)
	for _, opts := range []*SetOptions{{TTLSeconds: -1}, {Tags: []string{"a,b"}}, {Tags: []string{""}}, {Tags: []string{" x"}}, {Name: "\r\n"}} {
		var validation *ValidationError
		require.ErrorAs(t, client.Set(t.Context(), "key", 42, opts), &validation, "%+v", opts)
	}
	require.Error(t, client.Set(t.Context(), "key", make(chan int), nil), "accepted non-JSON value")
	require.Error(t, client.ExpireTag(t.Context(), nil, nil), "accepted empty tags")
	transport.assertDone()
}

func TestRuntimeHeadersAndTimeoutOverride(t *testing.T) {
	setTestEnvironment(t)
	t.Setenv("RUNTIME_CACHE_HEADERS", `{"x-runtime-routing":"route"}`)
	t.Setenv("RUNTIME_CACHE_TIMEOUT", "invalid")
	transport := &mockTransport{t: t, handlers: []func(*http.Request) *http.Response{
		func(req *http.Request) *http.Response {
			require.Equal(t, "route", req.Header.Get("X-Runtime-Routing"))
			return mockResponse(http.StatusOK, "", nil)
		},
	}}
	client, err := New(&ClientOptions{Timeout: time.Second, HTTPClient: &http.Client{Transport: transport}})
	require.NoError(t, err)
	t.Setenv("RUNTIME_CACHE_HEADERS", "{}")
	require.NoError(t, client.Delete(t.Context(), "key", nil))
	transport.assertDone()
}

func TestWriteStatuses(t *testing.T) {
	forbidden := func(*http.Request) *http.Response { return mockResponse(http.StatusForbidden, "", nil) }
	client, transport := newMockClient(t, nil, forbidden, forbidden, forbidden)
	for name, err := range map[string]error{
		"set":       client.Set(t.Context(), "key", 42, nil),
		"delete":    client.Delete(t.Context(), "key", nil),
		"expireTag": client.ExpireTag(t.Context(), []string{"tag"}, nil),
	} {
		var apiErr *APIError
		require.ErrorAs(t, err, &apiErr, name)
		require.Equal(t, name, apiErr.Operation)
		require.Equal(t, http.StatusForbidden, apiErr.StatusCode, name)
	}
	transport.assertDone()
}
