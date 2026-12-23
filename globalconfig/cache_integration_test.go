package globalconfig_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vercel/vercel-go/globalconfig"
)

func TestConditionalReads(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			if r.Header.Get("If-None-Match") != "" {
				t.Error("unexpected initial condition")
			}
			w.Header().Set("ETag", `"one"`)
			_, _ = w.Write([]byte(`{"version":1}`))
		case 2:
			if r.Header.Get("If-None-Match") != `"one"` {
				t.Error("missing exact ETag")
			}
			w.WriteHeader(http.StatusNotModified)
		case 3:
			if r.Header.Get("If-None-Match") != `"one"` {
				t.Error("missing ETag after 304")
			}
			w.Header().Set("ETag", `"two"`)
			_, _ = w.Write([]byte(`{"version":2}`))
		default:
			if r.Header.Get("If-None-Match") != `"two"` {
				t.Error("missing updated ETag")
			}
			w.WriteHeader(http.StatusNotModified)
		}
	}))
	defer server.Close()
	client := oracleTestClient(t, server.URL, nil)
	for _, want := range []string{`{"version":1}`, `{"version":1}`, `{"version":2}`, `{"version":2}`} {
		result, err := client.Get(context.Background(), "x", nil)
		if err != nil || string(result.Data) != want {
			t.Fatalf("Get = %s, %v; want %s", result.Data, err, want)
		}
		result.Data[0] = 'X'
	}
	if calls.Load() != 4 {
		t.Fatalf("got %d calls; production must revalidate", calls.Load())
	}
}

func TestCacheStaleStatus(t *testing.T) {
	for _, status := range []int{500, 502, 503, 504} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if calls.Add(1) == 1 {
					w.Header().Set("ETag", `"one"`)
					_, _ = w.Write([]byte(`null`))
					return
				}
				w.WriteHeader(status)
			}))
			defer server.Close()
			client := oracleTestClient(t, server.URL, nil)
			for range 2 {
				result, err := client.Get(context.Background(), "x", nil)
				if err != nil || string(result.Data) != "null" {
					t.Fatalf("Get = %s, %v", result.Data, err)
				}
			}
		})
	}
}

func TestCacheMissAndAuthorizationInvalidate(t *testing.T) {
	for _, status := range []int{401, 404} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch calls.Add(1) {
				case 1:
					w.Header().Set("ETag", `"one"`)
					_, _ = w.Write([]byte(`true`))
				case 2:
					if status == 404 {
						w.Header().Set("X-Edge-Config-Digest", "d")
					}
					w.WriteHeader(status)
				default:
					if r.Header.Get("If-None-Match") != "" {
						t.Error("obsolete cache retained")
					}
					w.WriteHeader(http.StatusServiceUnavailable)
				}
			}))
			defer server.Close()
			client := oracleTestClient(t, server.URL, nil)
			{
				_, err := client.Get(context.Background(), "x", nil)
				if err != nil {
					t.Fatal(err)
				}
			}
			_, err := client.Get(context.Background(), "x", nil)
			if status == 404 && !errors.Is(err, globalconfig.ErrNotFound) {
				t.Fatalf("want missing: %v", err)
			}
			if status == 401 {
				var api *globalconfig.APIError
				if !errors.As(err, &api) || api.StatusCode != http.StatusUnauthorized {
					t.Fatalf("want 401: %v", err)
				}
			}
			{
				_, err := client.Get(context.Background(), "x", nil)
				if err == nil {
					t.Fatal("stale data resurrected")
				}
			}
		})
	}
}

func TestHeadMissInvalidatesCachedGet(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			w.Header().Set("ETag", `"one"`)
			_, _ = w.Write([]byte(`true`))
		case 2:
			if r.Method != http.MethodHead || r.Header.Get("If-None-Match") != "" {
				t.Error("HEAD must not revalidate")
			}
			w.Header().Set("X-Edge-Config-Digest", "d")
			w.WriteHeader(http.StatusNotFound)
		default:
			if r.Header.Get("If-None-Match") != "" {
				t.Error("HEAD miss did not invalidate GET")
			}
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer server.Close()
	client := oracleTestClient(t, server.URL, nil)
	{
		_, err := client.Get(context.Background(), "x", nil)
		if err != nil {
			t.Fatal(err)
		}
	}
	{
		result, err := client.Has(context.Background(), "x", nil)
		if err != nil || result.Exists {
			t.Fatalf("Has = %v, %v", result.Exists, err)
		}
	}
	{
		_, err := client.Get(context.Background(), "x", nil)
		if err == nil {
			t.Fatal("missing item was resurrected")
		}
	}
}

func TestConcurrentColdGetDoesNotRepopulateAfterMiss(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			close(started)
			<-release
			w.Header().Set("ETag", `"old"`)
			_, _ = w.Write([]byte(`true`))
		case 2:
			if r.Method != http.MethodHead {
				t.Errorf("want HEAD, got %s", r.Method)
			}
			w.Header().Set("X-Edge-Config-Digest", "d")
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer server.Close()
	client := oracleTestClient(t, server.URL, nil)
	finished := make(chan error, 1)
	go func() { _, err := client.Get(context.Background(), "x", nil); finished <- err }()
	<-started
	{
		result, err := client.Has(context.Background(), "x", nil)
		if err != nil || result.Exists {
			t.Fatalf("Has = %v, %v", result.Exists, err)
		}
	}
	close(release)
	err := <-finished
	if err != nil {
		t.Fatal(err)
	}
	{
		_, err := client.Get(context.Background(), "x", nil)
		if err == nil {
			t.Fatal("in-flight old success was cached after definitive miss")
		}
	}
}

func TestColdMissInvalidatesConcurrentSuccess(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch calls.Add(1) {
		case 1:
			close(started)
			<-release
			w.Header().Set("X-Edge-Config-Digest", "d")
			w.WriteHeader(http.StatusNotFound)
		case 2:
			w.Header().Set("ETag", `"one"`)
			_, _ = w.Write([]byte(`true`))
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer server.Close()
	client := oracleTestClient(t, server.URL, nil)
	finished := make(chan error, 1)
	go func() { _, err := client.Get(context.Background(), "x", nil); finished <- err }()
	<-started
	{
		_, err := client.Get(context.Background(), "x", nil)
		if err != nil {
			t.Fatal(err)
		}
	}
	close(release)
	{
		err := <-finished
		if !errors.Is(err, globalconfig.ErrNotFound) {
			t.Fatalf("want missing: %v", err)
		}
	}
	{
		_, err := client.Get(context.Background(), "x", nil)
		if err == nil {
			t.Fatal("concurrent cached hit survived definitive miss")
		}
	}
}

func TestConcurrent304UsesCapturedResponse(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			w.Header().Set("ETag", `"one"`)
			_, _ = w.Write([]byte(`1`))
		case 2:
			close(started)
			<-release
			w.WriteHeader(http.StatusNotModified)
		case 3:
			w.Header().Set("ETag", `"two"`)
			_, _ = w.Write([]byte(`2`))
		default:
			if r.Header.Get("If-None-Match") != `"two"` {
				t.Error("newer ETag was lost")
			}
			w.WriteHeader(http.StatusNotModified)
		}
	}))
	defer server.Close()
	client := oracleTestClient(t, server.URL, nil)
	{
		_, err := client.Get(context.Background(), "x", nil)
		if err != nil {
			t.Fatal(err)
		}
	}
	type outcome struct {
		value string
		err   error
	}
	finished := make(chan outcome, 1)
	go func() {
		result, err := client.Get(context.Background(), "x", nil)
		finished <- outcome{string(result.Data), err}
	}()
	<-started
	{
		result, err := client.Get(context.Background(), "x", nil)
		if err != nil || string(result.Data) != "2" {
			t.Fatalf("new response = %s, %v", result.Data, err)
		}
	}
	close(release)
	old := <-finished
	if old.err != nil || old.value != "1" {
		t.Fatalf("304 response = %s, %v", old.value, old.err)
	}
	{
		result, err := client.Get(context.Background(), "x", nil)
		if err != nil || string(result.Data) != "2" {
			t.Fatalf("new cache = %s, %v", result.Data, err)
		}
	}
}

func TestUnrelatedMissDoesNotKeepOldCacheEntry(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ecfg_example/item/b" {
			w.Header().Set("X-Edge-Config-Digest", "d")
			w.WriteHeader(http.StatusNotFound)
			return
		}
		switch calls.Add(1) {
		case 1:
			w.Header().Set("ETag", `"one"`)
			_, _ = w.Write([]byte(`1`))
		case 2:
			close(started)
			<-release
			w.Header().Set("ETag", `"two"`)
			_, _ = w.Write([]byte(`2`))
		default:
			if r.Header.Get("If-None-Match") != `"two"` {
				t.Error("changed response was not cached")
			}
			w.WriteHeader(http.StatusNotModified)
		}
	}))
	defer server.Close()
	client := oracleTestClient(t, server.URL, nil)
	{
		_, err := client.Get(context.Background(), "a", nil)
		if err != nil {
			t.Fatal(err)
		}
	}
	finished := make(chan error, 1)
	go func() { _, err := client.Get(context.Background(), "a", nil); finished <- err }()
	<-started
	{
		_, err := client.Get(context.Background(), "b", nil)
		if !errors.Is(err, globalconfig.ErrNotFound) {
			t.Fatalf("want missing: %v", err)
		}
	}
	close(release)
	{
		err := <-finished
		if err != nil {
			t.Fatal(err)
		}
	}
	result, err := client.Get(context.Background(), "a", nil)
	if err != nil || string(result.Data) != "2" {
		t.Fatalf("Get = %s, %v", result.Data, err)
	}
}

func TestCacheDisabledAndExpired(t *testing.T) {
	for _, tc := range []struct {
		name   string
		window time.Duration
		expire bool
	}{{"disabled", -1, false}, {"expired", time.Second, true}} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if calls.Add(1) == 1 {
					w.Header().Set("ETag", `"one"`)
					_, _ = w.Write([]byte(`true`))
					return
				}
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			defer server.Close()
			client := oracleTestClient(t, server.URL, &globalconfig.ClientOptions{StaleIfError: tc.window})
			{
				_, err := client.Get(context.Background(), "x", nil)
				if err != nil {
					t.Fatal(err)
				}
			}
			if tc.expire {
				<-time.After(1100 * time.Millisecond)
			}
			{
				_, err := client.Get(context.Background(), "x", nil)
				if err == nil {
					t.Fatal("unexpected stale success")
				}
			}
		})
	}
}

func TestCacheCold304AndMalformedSuccess(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{{"cold-304", 304, ""}, {"invalid-json", 200, "{"}} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Header.Get("If-None-Match") != "" {
					t.Error("invalid response was cached")
				}
				w.Header().Set("ETag", `"bad"`)
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			client := oracleTestClient(t, server.URL, nil)
			for range 2 {
				{
					_, err := client.Get(context.Background(), "x", nil)
					if err == nil {
						t.Fatal("want error")
					}
				}
			}
		})
	}
}

func TestConcurrentCachedResultsAreOwned(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"one"`)
		if r.Header.Get("If-None-Match") != "" {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		_, _ = w.Write([]byte(`{"a":1}`))
	}))
	defer server.Close()
	client := oracleTestClient(t, server.URL, nil)
	{
		_, err := client.Get(context.Background(), "x", nil)
		if err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			result, err := client.Get(context.Background(), "x", nil)
			if err != nil || string(result.Data) != `{"a":1}` {
				t.Errorf("Get = %s, %v", result.Data, err)
				return
			}
			result.Data[0] = 'X'
		})
	}
	wg.Wait()
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCacheNetworkFailureAndCancellation(t *testing.T) {
	var calls atomic.Int32
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		err := r.Context().Err()
		if err != nil {
			return nil, fmt.Errorf("transport: %w", err)
		}
		if calls.Add(1) == 1 {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Etag": []string{`"one"`}}, Body: io.NopCloser(strings.NewReader(`true`))}, nil
		}
		return nil, errors.New("synthetic network outage")
	})
	client, err := globalconfig.NewFromConnectionString("https://example.test/ecfg_example?token=synthetic-token", &globalconfig.ClientOptions{HTTPClient: &http.Client{Transport: transport}, DisableDevelopmentCache: true})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		result, err := client.Get(context.Background(), "x", nil)
		if err != nil || string(result.Data) != "true" {
			t.Fatalf("Get = %s, %v", result.Data, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	{
		_, err := client.Get(ctx, "x", nil)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancellation masked: %v", err)
		}
	}
}

type failedResponseBody struct{}

func (failedResponseBody) Read([]byte) (int, error) { return 0, errors.New("synthetic body failure") }
func (failedResponseBody) Close() error             { return nil }

func TestCacheStaleAfterResponseBodyFailure(t *testing.T) {
	var calls atomic.Int32
	transport := roundTripFunc(func(*http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Etag": []string{`"one"`}}, Body: io.NopCloser(strings.NewReader(`true`))}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: failedResponseBody{}}, nil
	})
	client, err := globalconfig.NewFromConnectionString("https://example.test/ecfg_example?token=synthetic-token", &globalconfig.ClientOptions{HTTPClient: &http.Client{Transport: transport}, DisableDevelopmentCache: true})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		result, err := client.Get(context.Background(), "x", nil)
		if err != nil || string(result.Data) != "true" {
			t.Fatalf("Get = %s, %v", result.Data, err)
		}
	}
}

func TestCacheIsolationAndUntagged(t *testing.T) {
	var mu sync.Mutex
	seen := make(map[string]int)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen[r.Header.Get("Authorization")]++
		n := seen[r.Header.Get("Authorization")]
		mu.Unlock()
		if n == 1 && r.Header.Get("If-None-Match") != "" {
			t.Error("cache shared between clients")
		}
		if n == 1 && r.Header.Get("Authorization") == "Bearer token-a" {
			w.Header().Set("ETag", `"a"`)
		}
		if n > 1 && r.Header.Get("Authorization") == "Bearer token-b" && r.Header.Get("If-None-Match") != "" {
			t.Error("untagged response cached")
		}
		_, _ = w.Write([]byte(`true`))
	}))
	defer server.Close()
	for _, token := range []string{"token-a", "token-b"} {
		client, err := globalconfig.NewFromConnectionString(server.URL+"/ecfg_example?token="+token, &globalconfig.ClientOptions{DisableDevelopmentCache: true})
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			{
				_, err := client.Get(context.Background(), "x", nil)
				if err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}

func oracleTestClient(t *testing.T, serverURL string, options *globalconfig.ClientOptions) *globalconfig.Client {
	t.Helper()
	var opts globalconfig.ClientOptions
	if options != nil {
		opts = *options
	}
	opts.DisableDevelopmentCache = true
	client, err := globalconfig.NewFromConnectionString(serverURL+"/ecfg_example?token=synthetic-token", &opts)
	if err != nil {
		t.Fatal(err)
	}
	return client
}
