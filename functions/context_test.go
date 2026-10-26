package functions_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/vercel/vercel-go/functions"
)

func TestHeadersSnapshot(t *testing.T) {
	headers := make(http.Header)
	headers.Add("X-Value", "first")
	headers.Add("X-Value", "second")
	ctx := functions.WithHeaders(context.Background(), headers)

	headers["X-Value"][0] = "changed input"
	got := functions.Headers(ctx)
	if values := got.Values("X-Value"); len(values) != 2 || values[0] != "first" || values[1] != "second" {
		t.Fatalf("snapshot changed with input: %v", values)
	}
	got["X-Value"][0] = "changed output"
	got.Set("New", "value")
	if snapshot := functions.Headers(ctx); snapshot.Get("X-Value") != "first" || snapshot.Get("New") != "" {
		t.Fatalf("snapshot changed with output: %v", snapshot)
	}

	child := functions.WithHeaders(ctx, http.Header{"X-Value": {"child"}})
	if functions.Headers(child).Get("X-Value") != "child" || functions.Headers(ctx).Get("X-Value") != "first" {
		t.Fatal("child snapshot changed parent")
	}
	if functions.Headers(context.Background()) != nil {
		t.Fatal("expected nil without WithHeaders")
	}
	if functions.Headers(functions.WithHeaders(ctx, nil)) != nil {
		t.Fatal("nil headers should shadow parent headers")
	}
}

func TestWithHeadersPreservesContext(t *testing.T) {
	type key struct{}
	deadline := time.Now().Add(time.Hour)
	parent, cancel := context.WithDeadline(context.WithValue(context.Background(), key{}, "value"), deadline)
	defer cancel()
	ctx := functions.WithHeaders(parent, nil)
	if got, ok := ctx.Deadline(); !ok || !got.Equal(deadline) {
		t.Fatalf("Deadline() = %v, %v; want %v, true", got, ok, deadline)
	}
	if ctx.Value(key{}) != "value" {
		t.Fatal("parent value lost")
	}
	cancel()
	if ctx.Err() != context.Canceled {
		t.Fatalf("Err() = %v; want context.Canceled", ctx.Err())
	}
	select {
	case <-ctx.Done():
	default:
		t.Fatal("Done was not closed")
	}
}

func TestHeadersConcurrentRequests(t *testing.T) {
	shared := functions.WithHeaders(context.Background(), http.Header{"X-Value": {"parent"}})
	var wg sync.WaitGroup
	for i := range 32 {
		wg.Go(func() {
			value := strconv.Itoa(i)
			headers := functions.Headers(shared)
			headers.Set("X-Value", value)
			ctx := functions.WithHeaders(shared, headers)
			if got := functions.Headers(ctx).Get("X-Value"); got != value {
				t.Errorf("request %s got %s", value, got)
			}
		})
	}
	wg.Wait()
	if got := functions.Headers(shared).Get("X-Value"); got != "parent" {
		t.Fatalf("parent changed: %s", got)
	}
}

func TestRequestContext(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers := functions.Headers(r.Context())
		geo, err := functions.Geolocation(headers)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		_, _ = fmt.Fprintf(w, "%s: %s (%s)", functions.IPAddress(headers), geo.City, geo.Region)
	})
	middleware := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := functions.WithHeaders(r.Context(), r.Header)
		handler.ServeHTTP(w, r.WithContext(ctx))
	})
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
	r.Header.Set("X-Real-IP", "192.0.2.1")
	r.Header.Set("X-Vercel-Ip-City", "S%C3%A3o%20Paulo")
	r.Header.Set("X-Vercel-Id", "gru1:iad1::request-id")
	w := httptest.NewRecorder()
	middleware.ServeHTTP(w, r)
	if w.Code != http.StatusOK || w.Body.String() != "192.0.2.1: São Paulo (gru1)" {
		t.Fatalf("response = %d %q", w.Code, w.Body.String())
	}
}
