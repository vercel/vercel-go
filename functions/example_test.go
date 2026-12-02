package functions_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/vercel/vercel-go/functions"
)

func ExampleEnvFrom() {
	env := functions.EnvFrom(map[string]string{
		"VERCEL_ENV":    "preview",
		"VERCEL_REGION": "iad1",
	})
	fmt.Println(env.DeploymentEnv, env.Region)
	// Output: preview iad1
}

func ExampleGeolocation() {
	headers := make(http.Header)
	headers.Set("X-Vercel-Ip-City", "S%C3%A3o%20Paulo")
	headers.Set("X-Vercel-Ip-Country", "BR")
	headers.Set("X-Vercel-Id", "gru1:iad1::request-id")

	geo, err := functions.Geolocation(headers)
	if err != nil {
		panic(err)
	}
	fmt.Println(geo.City, geo.Country, geo.Region)
	// Output: São Paulo BR gru1
}

func ExampleWithHeaders() {
	headers := make(http.Header)
	headers.Set("X-Real-IP", "192.0.2.1")
	ctx := functions.WithHeaders(context.Background(), headers)

	fmt.Println(functions.IPAddress(functions.Headers(ctx)))
	// Output: 192.0.2.1
}

func ExampleHandler() {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintln(w, "hello")
	})
	handler := functions.Handler(mux)

	r := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	fmt.Print(w.Body.String())
	// Output: hello
}

func ExampleWaitUntil() {
	done := make(chan struct{})
	handler := functions.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		functions.WaitUntil(r.Context(), func(context.Context) {
			defer close(done)
			fmt.Println("recording the visit")
		})
		_, _ = fmt.Fprintln(w, "hello")
	}))

	r := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	<-done
	fmt.Print(w.Body.String())
	// Output:
	// recording the visit
	// hello
}

func ExampleDeadline() {
	done := make(chan struct{})
	handler := functions.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		functions.WaitUntil(r.Context(), func(ctx context.Context) {
			defer close(done)
			// Skip work that can't finish before Vercel stops the invocation.
			// Outside Vercel there is no deadline, so the work always runs.
			if deadline, ok := functions.Deadline(ctx); ok && time.Until(deadline) < time.Minute {
				fmt.Println("skipping the sync, less than a minute left")
				return
			}
			fmt.Println("syncing")
		})
		_, _ = fmt.Fprintln(w, "hello")
	}))

	r := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	<-done
	fmt.Print(w.Body.String())
	// Output:
	// syncing
	// hello
}
