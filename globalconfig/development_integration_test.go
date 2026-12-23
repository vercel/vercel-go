package globalconfig_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vercel/vercel-go/globalconfig"
)

func developmentClient(t *testing.T, serverURL string) *globalconfig.Client {
	t.Helper()
	t.Setenv("NODE_ENV", "development")
	t.Setenv("GLOBAL_CONFIG_DISABLE_DEVELOPMENT_SWR", "0")
	t.Setenv("VERCEL_ENV", "")
	client, err := globalconfig.NewFromConnectionString(serverURL+"/ecfg_example?token=synthetic-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestDevelopmentColdFlightAndCanceledWaiters(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
		if r.URL.Path != "/ecfg_example/items" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		w.Header().Set("X-Edge-Config-Digest", "d1")
		_, _ = w.Write([]byte(`{"x":true}`))
	}))
	defer server.Close()
	client := developmentClient(t, server.URL)
	first := make(chan error, 1)
	go func() {
		result, err := client.Get(context.Background(), "x", nil)
		if err == nil && string(result.Data) != "true" {
			err = fmt.Errorf("unexpected value %s", result.Data)
		}
		first <- err
	}()
	<-started
	const n = 12
	waiters := make(chan error, n)
	ctx, cancel := context.WithCancel(context.Background())
	entered := make(chan struct{}, n)
	for range n {
		go func() { entered <- struct{}{}; _, err := client.Get(ctx, "x", nil); waiters <- err }()
	}
	for range n {
		<-entered
	}
	cancel()
	for range n {
		err := <-waiters
		if !errors.Is(err, context.Canceled) {
			t.Errorf("waiter = %v", err)
		}
	}
	if calls.Load() != 1 {
		t.Errorf("cold reads issued %d loads", calls.Load())
	}
	close(release)
	err := <-first
	if err != nil {
		t.Fatal(err)
	}
}

func TestDevelopmentSnapshotRefreshAndOwnership(t *testing.T) {
	refreshStarted := make(chan struct{})
	releaseRefresh := make(chan struct{})
	thirdStarted := make(chan struct{})
	releaseThird := make(chan struct{})
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ecfg_example/items" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		switch calls.Add(1) {
		case 1:
			w.Header().Set("X-Edge-Config-Digest", "d1")
			_, _ = w.Write([]byte(`{"x":{"v":1},"nullable":null}`))
		case 2:
			close(refreshStarted)
			<-releaseRefresh
			w.Header().Set("X-Edge-Config-Digest", "d2")
			_, _ = w.Write([]byte(`{"x":{"v":2}}`))
		default:
			select {
			case <-thirdStarted:
			default:
				close(thirdStarted)
			}
			<-releaseThird
			w.Header().Set("X-Edge-Config-Digest", "d2")
			_, _ = w.Write([]byte(`{"x":{"v":2}}`))
		}
	}))
	defer server.Close()
	client := developmentClient(t, server.URL)
	result, err := client.Get(context.Background(), "x", nil)
	if err != nil || string(result.Data) != `{"v":1}` {
		t.Fatalf("cold Get = %s, %v", result.Data, err)
	}
	result.Data[0] = 'X'
	result, err = client.Get(context.Background(), "x", nil)
	if err != nil || string(result.Data) != `{"v":1}` {
		t.Fatalf("stale Get = %s, %v", result.Data, err)
	}
	<-refreshStarted
	all, err := client.GetAll(context.Background(), nil, nil)
	if err != nil || string(all.Items["nullable"]) != "null" {
		t.Fatalf("GetAll = %v, %v", all.Items, err)
	}
	all.Items["x"][0] = 'X'
	delete(all.Items, "nullable")
	has, hasErr := client.Has(context.Background(), "nullable", nil)
	if hasErr != nil || !has.Exists {
		t.Fatalf("Has = %v, %v", has.Exists, hasErr)
	}
	_, missingErr := client.Get(context.Background(), "missing", nil)
	if !errors.Is(missingErr, globalconfig.ErrNotFound) {
		t.Fatalf("missing = %v", missingErr)
	}
	digest, digestErr := client.Digest(context.Background(), nil)
	if digestErr != nil || digest.Digest != "d1" {
		t.Fatalf("digest = %v, %v", digest, digestErr)
	}
	if calls.Load() != 2 {
		t.Fatalf("concurrent refresh count = %d", calls.Load())
	}
	close(releaseRefresh)
	deadline := time.After(3 * time.Second)
	for {
		result, err = client.Get(context.Background(), "x", nil)
		if err != nil {
			t.Fatal(err)
		}
		if string(result.Data) == `{"v":2}` {
			break
		}
		select {
		case <-deadline:
			t.Fatal("refresh did not publish")
		default:
			runtime.Gosched()
		}
	}
	<-thirdStarted
	{
		digest, err := client.Digest(context.Background(), nil)
		if err != nil || digest.Digest != "d2" {
			t.Fatalf("refreshed digest = %v, %v", digest, err)
		}
	}
	close(releaseThird)
}

func TestDevelopmentColdNonOKFallsBack(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path == "/ecfg_example/items" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if r.URL.Path != "/ecfg_example/item/x" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`true`))
	}))
	defer server.Close()
	client := developmentClient(t, server.URL)
	result, err := client.Get(context.Background(), "x", nil)
	if err != nil || string(result.Data) != "true" || calls.Load() != 2 {
		t.Fatalf("fallback = %s, %v, calls %d", result.Data, err, calls.Load())
	}
}

func TestDevelopmentBypass(t *testing.T) {
	for _, tc := range []struct {
		name, node, primary, legacy                  string
		unsetPrimary, disabled, consistent, snapshot bool
	}{
		{name: "production", node: "production"},
		{name: "option", node: "development", disabled: true},
		{name: "primary-flag", node: "development", primary: "1"},
		{name: "legacy-flag", node: "development", legacy: "1", unsetPrimary: true},
		{name: "primary-precedence", node: "development", primary: "0", legacy: "1", snapshot: true},
		{name: "consistent", node: "development", consistent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("NODE_ENV", tc.node)
			t.Setenv("GLOBAL_CONFIG_DISABLE_DEVELOPMENT_SWR", tc.primary)
			t.Setenv("EDGE_CONFIG_DISABLE_DEVELOPMENT_SWR", tc.legacy)
			if tc.unsetPrimary {
				err := os.Unsetenv("GLOBAL_CONFIG_DISABLE_DEVELOPMENT_SWR")
				if err != nil {
					t.Fatal(err)
				}
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.snapshot {
					if r.URL.Path != "/ecfg_example/items" {
						t.Errorf("want snapshot, got %s", r.URL.Path)
					}
					_, _ = w.Write([]byte(`{"x":true}`))
					return
				}
				if r.URL.Path != "/ecfg_example/item/x" {
					t.Errorf("want direct read, got %s", r.URL.Path)
				}
				if tc.consistent && r.Header.Get("X-Edge-Config-Min-Updated-At") != "9007199254740991" {
					t.Error("missing consistency header")
				}
				_, _ = w.Write([]byte(`true`))
			}))
			defer server.Close()
			client, err := globalconfig.NewFromConnectionString(server.URL+"/ecfg_example?token=synthetic-token", &globalconfig.ClientOptions{DisableDevelopmentCache: tc.disabled})
			if err != nil {
				t.Fatal(err)
			}
			result, err := client.Get(context.Background(), "x", &globalconfig.ReadOptions{ConsistentRead: tc.consistent})
			if err != nil || string(result.Data) != "true" {
				t.Fatalf("read = %s, %v", result.Data, err)
			}
		})
	}
}

func TestDevelopmentDigestWithoutHeaderAndNoTimer(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"x":true}`))
	}))
	defer server.Close()
	client := developmentClient(t, server.URL)
	result, err := client.Digest(context.Background(), nil)
	if err != nil || result.Digest != "" {
		t.Fatalf("digest without header = %q, %v", result.Digest, err)
	}
	<-time.After(50 * time.Millisecond)
	if calls.Load() != 1 {
		t.Fatalf("idle client sent %d requests", calls.Load())
	}
}

func TestDevelopment304PreservesDigest(t *testing.T) {
	thirdStarted := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			w.Header().Set("ETag", `"one"`)
			w.Header().Set("X-Edge-Config-Digest", "d1")
			_, _ = w.Write([]byte(`{"x":true}`))
		case 2:
			if r.Header.Get("If-None-Match") != `"one"` {
				t.Error("missing revalidation")
			}
			w.WriteHeader(http.StatusNotModified)
		default:
			select {
			case <-thirdStarted:
			default:
				close(thirdStarted)
			}
			<-release
			w.WriteHeader(http.StatusNotModified)
		}
	}))
	defer server.Close()
	client := developmentClient(t, server.URL)
	{
		_, err := client.Get(context.Background(), "x", nil)
		if err != nil {
			t.Fatal(err)
		}
	}
	{
		_, err := client.Get(context.Background(), "x", nil)
		if err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.After(3 * time.Second)
	for calls.Load() < 3 {
		{
			_, err := client.Get(context.Background(), "x", nil)
			if err != nil {
				t.Fatal(err)
			}
		}
		select {
		case <-deadline:
			t.Fatal("304 did not complete")
		default:
			runtime.Gosched()
		}
	}
	<-thirdStarted
	result, err := client.Digest(context.Background(), nil)
	if err != nil || result.Digest != "d1" {
		t.Fatalf("digest after 304 = %q, %v", result.Digest, err)
	}
	close(release)
}

func TestDevelopmentMalformedColdLoadCanRetry(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			_, _ = w.Write([]byte(`{`))
			return
		}
		w.Header().Set("X-Edge-Config-Digest", "d")
		_, _ = w.Write([]byte(`{"x":true}`))
	}))
	defer server.Close()
	client := developmentClient(t, server.URL)
	{
		_, err := client.Get(context.Background(), "x", nil)
		if err == nil {
			t.Fatal("malformed snapshot succeeded")
		}
	}
	result, err := client.Get(context.Background(), "x", nil)
	if err != nil || string(result.Data) != "true" {
		t.Fatalf("retry = %s, %v", result.Data, err)
	}
}
