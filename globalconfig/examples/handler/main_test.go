package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/vercel/vercel-go/globalconfig"
)

func testHandler(t *testing.T, upstream http.HandlerFunc) http.Handler {
	t.Helper()
	t.Setenv("NODE_ENV", "production")
	server := httptest.NewServer(upstream)
	t.Cleanup(server.Close)
	t.Setenv("GLOBAL_CONFIG", server.URL+"/ecfg_example?token=fake")
	c, err := globalconfig.NewFromEnv(nil)
	if err != nil {
		t.Fatal(err)
	}
	return configHandler(c)
}

func TestConfigHandler(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		body       string
		wantStatus int
		wantBody   string
	}{
		{"baseline", 200, `{"enabled":false}`, 200, `{"enabled":false}`},
		{"updated", 200, `{"enabled":true}`, 200, `{"enabled":true}`},
		{"null", 200, `null`, 200, `null`},
		{"missing", 404, ``, 404, "404 page not found\n"},
		{"outage", 503, `internal details`, 502, "configuration unavailable\n"},
	}
	responses := make(chan int, 1)
	handler := testHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ecfg_example/item/synthetic_probe" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		select {
		case i := <-responses:
			tc := cases[i]
			w.Header().Set("x-edge-config-digest", "example")
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.body)
		default:
			t.Error("unexpected extra request")
		}
	})
	for i, tc := range cases {
		responses <- i
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/?key=other", nil))
		if w.Code != tc.wantStatus || w.Body.String() != tc.wantBody {
			t.Fatalf("%s: got %d %q, want %d %q", tc.name, w.Code, w.Body.String(), tc.wantStatus, tc.wantBody)
		}
		if w.Code == 200 && (w.Header().Get("Content-Type") != "application/json" || w.Header().Get("Cache-Control") != "private, no-store") {
			t.Errorf("%s: incorrect JSON response headers", tc.name)
		}
	}
}

func TestConfigHandlerCancellation(t *testing.T) {
	started := make(chan struct{})
	canceled := make(chan struct{})
	release := make(chan struct{})
	handler := testHandler(t, func(_ http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-r.Context().Done():
			close(canceled)
		case <-release:
		}
	})
	defer close(release)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, "GET", "/", nil))
	}()
	timeout := time.After(5 * time.Second)
	select {
	case <-started:
	case <-timeout:
		t.Fatal("upstream request did not start")
	}
	cancel()
	select {
	case <-canceled:
	case <-timeout:
		t.Fatal("upstream request was not canceled")
	}
	select {
	case <-done:
	case <-timeout:
		t.Fatal("handler did not return")
	}
}
