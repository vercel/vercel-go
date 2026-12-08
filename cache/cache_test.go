package cache

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Handlers run outside the test goroutine, so they use assert instead of require.
func testClient(t *testing.T, handler http.HandlerFunc, opts *ClientOptions) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	t.Setenv("RUNTIME_CACHE_ENDPOINT", server.URL+"/v1/suspense-cache/")
	t.Setenv("RUNTIME_CACHE_HEADERS", "{}")
	t.Setenv("RUNTIME_CACHE_TIMEOUT", "")
	t.Setenv("RUNTIME_CACHE_DISABLE_BUILD_CACHE", "")
	client, err := NewFromEnv(opts)
	require.NoError(t, err)
	return client
}

func TestProtocol(t *testing.T) {
	var methods []string
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		assert.Empty(t, r.Header.Get("Authorization"), "client supplied a credential in Hive mode")
		if strings.HasSuffix(r.URL.Path, "/revalidate") {
			assert.Equal(t, "a&b,c?d", r.URL.Query().Get("tags"))
			return
		}
		assert.Equal(t, "/v1/suspense-cache/ns$2c70e12b7a0646f92279f427c7b38e7334d8e5389cff167a1dc30e73f826b683", r.URL.Path)
		switch r.Method {
		case http.MethodPost:
			body, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			assert.Equal(t, `{"value":42}`, string(body))
			for k, want := range map[string]string{"X-Vercel-Revalidate": "60", "X-Vercel-Cache-Tags": "a&b,c?d", "X-Vercel-Cache-Item-Name": "display", "Content-Type": "application/json"} {
				assert.Equal(t, want, r.Header.Get(k), k)
			}
		case http.MethodGet:
			w.Header().Set("X-Vercel-Cache-State", "fresh")
			_, _ = io.WriteString(w, `{"value":42}`)
		}
	}, &ClientOptions{Namespace: "ns"})
	err := client.Set(t.Context(), "key", map[string]int{"value": 42}, &SetOptions{TTLSeconds: 60, Tags: []string{"a&b", "c?d"}, Name: "display"})
	require.NoError(t, err)
	result, err := client.Get(t.Context(), "key", nil)
	require.NoError(t, err)
	require.Equal(t, `{"value":42}`, string(result.Data))
	require.NoError(t, client.Delete(t.Context(), "key", nil))
	require.NoError(t, client.ExpireTag(t.Context(), []string{"a&b", "c?d"}, nil))
	require.Equal(t, []string{http.MethodPost, http.MethodGet, http.MethodDelete, http.MethodPost}, methods)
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
			client := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("X-Vercel-Cache-State", tc.state)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}, nil)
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
			t.Setenv("RUNTIME_CACHE_ENDPOINT", "https://cache.test/v1/suspense-cache/")
			t.Setenv("RUNTIME_CACHE_HEADERS", "{}")
			t.Setenv("RUNTIME_CACHE_TIMEOUT", "")
			t.Setenv("RUNTIME_CACHE_DISABLE_BUILD_CACHE", "")
			t.Setenv(tc.field, tc.value)
			_, err := NewFromEnv(nil)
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
	client := testClient(t, func(_ http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/suspense-cache/a%2Fb%3Fc%23d", r.URL.EscapedPath())
		assert.Empty(t, r.URL.RawQuery)
	}, &ClientOptions{KeyHashFunction: func(s string) string { return s }})
	require.NoError(t, client.Delete(t.Context(), "a/b?c#d", nil))
	// "a\xed\xa0\x80b" encodes a lone surrogate. JS hashes one as U+FFFD, but it
	// is invalid UTF-8 in Go, so the client rejects it like any invalid key.
	for _, key := range []string{"", ".", "..", "revalidate", "\xff", "a\xed\xa0\x80b"} {
		var validation *ValidationError
		require.ErrorAs(t, client.Delete(t.Context(), key, nil), &validation, "accepted key %q", key)
	}
}

func TestCancellationAndBodyTimeout(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Vercel-Cache-State", "fresh")
		w.WriteHeader(http.StatusOK)
		flusher, ok := w.(http.Flusher)
		if !assert.True(t, ok, "missing Flusher") {
			return
		}
		flusher.Flush()
		<-r.Context().Done()
	}, &ClientOptions{Timeout: 30 * time.Millisecond})
	_, err := client.Get(t.Context(), "key", nil)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, client.Delete(ctx, "key", nil), context.Canceled)
}

func TestRedirectAndOptionsCopy(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { assert.Fail(t, "redirect followed") }))
	defer target.Close()
	original := &http.Client{}
	opts := &ClientOptions{HTTPClient: original, Namespace: "before"}
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Contains(t, r.URL.Path, "before$", "options mutated")
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}, opts)
	opts.Namespace = "after"
	require.Nil(t, original.CheckRedirect, "mutated caller's HTTP client")
	var apiErr *APIError
	require.ErrorAs(t, client.Delete(t.Context(), "key", nil), &apiErr)
	require.Equal(t, http.StatusTemporaryRedirect, apiErr.StatusCode)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDefaultHTTPClient(t *testing.T) {
	original := *http.DefaultClient
	t.Cleanup(func() { *http.DefaultClient = original })
	var used bool
	http.DefaultClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		used = true
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody, Request: r}, nil
	})
	client := testClient(t, func(http.ResponseWriter, *http.Request) { assert.Fail(t, "bypassed http.DefaultClient") }, nil)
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
			require.ErrorContains(t, err, "NewFromEnv")
			require.ErrorIs(t, client.Set(t.Context(), "key", 1, nil), errNotInitialized)
			require.ErrorIs(t, client.Delete(t.Context(), "key", nil), errNotInitialized)
			require.ErrorIs(t, client.ExpireTag(t.Context(), []string{"tag"}, nil), errNotInitialized)
		})
	}
}

func TestConcurrentUseAndEnvironmentSnapshot(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Vercel-Cache-State", "fresh")
		_, _ = io.WriteString(w, `42`)
	}, nil)
	t.Setenv("RUNTIME_CACHE_ENDPOINT", "invalid")
	t.Setenv("RUNTIME_CACHE_HEADERS", "invalid")
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			_, err := client.Get(t.Context(), "key", nil)
			assert.NoError(t, err)
		})
	}
	wg.Wait()
}

func TestInvalidSetAndTags(t *testing.T) {
	client := testClient(t, func(http.ResponseWriter, *http.Request) { assert.Fail(t, "unexpected request") }, nil)
	for _, opts := range []*SetOptions{{TTLSeconds: -1}, {Tags: []string{"a,b"}}, {Tags: []string{""}}, {Tags: []string{" x"}}, {Name: "\r\n"}} {
		var validation *ValidationError
		require.ErrorAs(t, client.Set(t.Context(), "key", 42, opts), &validation, "%+v", opts)
	}
	require.Error(t, client.Set(t.Context(), "key", make(chan int), nil), "accepted non-JSON value")
	require.Error(t, client.ExpireTag(t.Context(), nil, nil), "accepted empty tags")
}

func TestRuntimeHeadersAndTimeoutOverride(t *testing.T) {
	testClient(t, func(_ http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "route", r.Header.Get("X-Runtime-Routing"))
	}, nil)
	t.Setenv("RUNTIME_CACHE_HEADERS", `{"x-runtime-routing":"route"}`)
	t.Setenv("RUNTIME_CACHE_TIMEOUT", "invalid")
	client, err := NewFromEnv(&ClientOptions{Timeout: time.Second})
	require.NoError(t, err)
	t.Setenv("RUNTIME_CACHE_HEADERS", "{}")
	require.NoError(t, client.Delete(t.Context(), "key", nil))
}

func TestWriteStatuses(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }, nil)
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
}
