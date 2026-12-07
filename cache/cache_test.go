package cache

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func testClient(t *testing.T, handler http.HandlerFunc, opts *ClientOptions) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	t.Setenv("RUNTIME_CACHE_ENDPOINT", server.URL+"/v1/suspense-cache/")
	t.Setenv("RUNTIME_CACHE_HEADERS", "{}")
	t.Setenv("RUNTIME_CACHE_TIMEOUT", "")
	t.Setenv("RUNTIME_CACHE_DISABLE_BUILD_CACHE", "")
	client, err := NewFromEnv(opts)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestProtocol(t *testing.T) {
	var methods []string
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		if r.Header.Get("Authorization") != "" {
			t.Error("client supplied a credential in Hive mode")
		}
		if strings.HasSuffix(r.URL.Path, "/revalidate") {
			if r.URL.Query().Get("tags") != "a&b,c?d" {
				t.Errorf("tags = %q", r.URL.RawQuery)
			}
			return
		}
		if r.URL.Path != "/v1/suspense-cache/ns$b876d32" {
			t.Errorf("path = %s", r.URL.Path)
		}
		switch r.Method {
		case http.MethodPost:
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			if string(body) != `{"value":42}` {
				t.Errorf("body = %s", body)
			}
			for k, want := range map[string]string{"X-Vercel-Revalidate": "60", "X-Vercel-Cache-Tags": "a&b,c?d", "X-Vercel-Cache-Item-Name": "display", "Content-Type": "application/json"} {
				if r.Header.Get(k) != want {
					t.Errorf("%s = %q", k, r.Header.Get(k))
				}
			}
		case http.MethodGet:
			w.Header().Set("X-Vercel-Cache-State", "fresh")
			_, _ = io.WriteString(w, `{"value":42}`)
		}
	}, &ClientOptions{Namespace: "ns"})
	err := client.Set(t.Context(), "key", map[string]int{"value": 42}, &SetOptions{TTLSeconds: 60, Tags: []string{"a&b", "c?d"}, Name: "display"})
	if err != nil {
		t.Fatal(err)
	}
	result, err := client.Get(t.Context(), "key", nil)
	if err != nil || string(result.Data) != `{"value":42}` {
		t.Fatalf("get: %s, %v", result.Data, err)
	}
	err = client.Delete(t.Context(), "key", nil)
	if err != nil {
		t.Fatal(err)
	}
	err = client.ExpireTag(t.Context(), []string{"a&b", "c?d"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(methods, ",") != "POST,GET,DELETE,POST" {
		t.Fatal(methods)
	}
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
			if errors.Is(err, ErrNotFound) != tc.miss || (err != nil) != (tc.miss || tc.fail) {
				t.Fatalf("error: %v", err)
			}
			if err == nil && string(result.Data) != tc.body {
				t.Fatalf("data: %s", result.Data)
			}
			if tc.status == 503 {
				var apiErr *APIError
				if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusServiceUnavailable || strings.Contains(err.Error(), "secret") {
					t.Fatalf("API error: %v", err)
				}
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
			if !errors.As(err, &validation) || validation.Parameter != tc.field || !strings.HasPrefix(err.Error(), tc.field+" ") {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

func TestHashAndEscaping(t *testing.T) {
	for key, want := range map[string]string{"": "1505", "key": "b876d32", "hello": "a9cede7", "😀": "50fe98"} {
		if got := defaultKeyHash(key); got != want {
			t.Errorf("hash(%q) = %s, want %s", key, got, want)
		}
	}
	client := testClient(t, func(_ http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() != "/v1/suspense-cache/a%2Fb%3Fc%23d" || r.URL.RawQuery != "" {
			t.Errorf("URL: %s", r.URL)
		}
	}, &ClientOptions{KeyHashFunction: func(s string) string { return s }})
	err := client.Delete(t.Context(), "a/b?c#d", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"", ".", "..", "revalidate", "\xff"} {
		err = client.Delete(t.Context(), key, nil)
		if err == nil {
			t.Errorf("accepted key %q", key)
		}
	}
}

func TestCancellationAndBodyTimeout(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Vercel-Cache-State", "fresh")
		w.WriteHeader(http.StatusOK)
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Error("missing Flusher")
			return
		}
		flusher.Flush()
		<-r.Context().Done()
	}, &ClientOptions{Timeout: 30 * time.Millisecond})
	_, err := client.Get(t.Context(), "key", nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err = client.Delete(ctx, "key", nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
}

func TestRedirectAndOptionsCopy(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("redirect followed") }))
	defer target.Close()
	original := &http.Client{}
	opts := &ClientOptions{HTTPClient: original, Namespace: "before"}
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "before$") {
			t.Errorf("options mutated: %s", r.URL)
		}
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}, opts)
	opts.Namespace = "after"
	if original.CheckRedirect != nil {
		t.Fatal("mutated caller's HTTP client")
	}
	err := client.Delete(t.Context(), "key", nil)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusTemporaryRedirect {
		t.Fatalf("redirect: %v", err)
	}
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
	client := testClient(t, func(http.ResponseWriter, *http.Request) { t.Error("bypassed http.DefaultClient") }, nil)
	if http.DefaultClient.CheckRedirect != nil {
		t.Fatal("mutated http.DefaultClient")
	}
	err := client.Delete(t.Context(), "key", nil)
	if err != nil || !used {
		t.Fatalf("delete: %v, used http.DefaultClient: %v", err, used)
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
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
}

func TestInvalidSetAndTags(t *testing.T) {
	client := testClient(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected request") }, nil)
	for _, opts := range []*SetOptions{{TTLSeconds: -1}, {Tags: []string{"a,b"}}, {Tags: []string{""}}, {Tags: []string{" x"}}, {Name: "\r\n"}} {
		var validation *ValidationError
		err := client.Set(t.Context(), "key", 42, opts)
		if !errors.As(err, &validation) {
			t.Fatalf("error = %v", err)
		}
	}
	err := client.Set(t.Context(), "key", make(chan int), nil)
	if err == nil {
		t.Fatal("accepted non-JSON value")
	}
	err = client.ExpireTag(t.Context(), nil, nil)
	if err == nil {
		t.Fatal("accepted empty tags")
	}
}

func TestRuntimeHeadersAndTimeoutOverride(t *testing.T) {
	testClient(t, func(_ http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Runtime-Routing") != "route" {
			t.Error("missing runtime header")
		}
	}, nil)
	t.Setenv("RUNTIME_CACHE_HEADERS", `{"x-runtime-routing":"route"}`)
	t.Setenv("RUNTIME_CACHE_TIMEOUT", "invalid")
	client, err := NewFromEnv(&ClientOptions{Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("RUNTIME_CACHE_HEADERS", "{}")
	err = client.Delete(t.Context(), "key", nil)
	if err != nil {
		t.Fatal(err)
	}
}

func TestWriteStatuses(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }, nil)
	for name, err := range map[string]error{
		"set":       client.Set(t.Context(), "key", 42, nil),
		"delete":    client.Delete(t.Context(), "key", nil),
		"expireTag": client.ExpireTag(t.Context(), []string{"tag"}, nil),
	} {
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Operation != name || apiErr.StatusCode != http.StatusForbidden {
			t.Errorf("%s: %v", name, err)
		}
	}
}
