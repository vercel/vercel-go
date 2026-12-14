// Command vercel is a small HTTP API that shows vercel-go/functions in a Vercel Function
//
// GET / reports the deployment that served the request and the client that sent it. Run it locally with `PORT=3000 go run .`, where Vercel's system environment variables and proxy headers are absent, so most fields are empty and the client region is dev1
//
// GET /wait-until responds immediately and keeps the invocation active while a background task runs, which logs when it finishes. Locally, the task still runs, but nothing holds the process
//
// GET /metric records functions.go.smoke in Vercel Observability on a supported deployment
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/vercel/vercel-go/functions"
)

// headerTimeout bounds how long a client may take to send its request headers
const headerTimeout = 10 * time.Second

// backgroundWork is how long the /wait-until task runs after the response is sent
const backgroundWork = 3 * time.Second

func main() {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", describe)
	mux.HandleFunc("GET /wait-until", scheduleWork)
	mux.HandleFunc("GET /metric", recordMetric)

	port := os.Getenv("PORT")
	if port == "" {
		port = "3000"
	}

	// Vercel routes traffic to the port it assigns through the environment
	server := &http.Server{
		Addr:              ":" + port,
		Handler:           functions.Handler(withHeaders(mux)),
		ReadHeaderTimeout: headerTimeout,
	}
	log.Fatal(server.ListenAndServe())
}

// withHeaders stores the request headers in the request context, so code that only receives a context can still read them
func withHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(functions.WithHeaders(r.Context(), r.Header)))
	})
}

func describe(w http.ResponseWriter, r *http.Request) {
	client, err := describeClient(r.Context())
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}

	// Pick fields rather than returning the whole snapshot, because it includes AutomationBypassSecret
	env := functions.GetEnv()
	writeJSON(w, http.StatusOK, map[string]any{
		"deployment": map[string]any{
			"environment": env.DeploymentEnv,
			"url":         env.URL,
			"region":      env.Region,
			"commit":      env.GitCommitSHA,
		},
		"client": client,
	})
}

// scheduleWork responds before its background task finishes, then logs how long the task took
func scheduleWork(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	functions.WaitUntil(r.Context(), func(ctx context.Context) {
		timer := time.NewTimer(backgroundWork)
		defer timer.Stop()

		select {
		case <-timer.C:
			log.Printf("background task finished after %s", time.Since(started).Round(time.Millisecond))
		case <-ctx.Done():
			log.Printf("background task stopped after %s: %v", time.Since(started).Round(time.Millisecond), ctx.Err())
		}
	})

	response := map[string]any{"scheduled": true}
	if deadline, ok := functions.Deadline(r.Context()); ok {
		response["deadline"] = deadline.UTC().Format(time.RFC3339)
	}
	writeJSON(w, http.StatusAccepted, response)
}

func recordMetric(w http.ResponseWriter, r *http.Request) {
	functions.Metric(r.Context(), "functions.go.smoke", 1, nil)
	w.WriteHeader(http.StatusNoContent)
}

// describeClient reads the headers withHeaders stored, as code below the HTTP handler would
//
// The fields match the object geolocation returns in @vercel/functions, so region is the edge region rather than the deployment's
func describeClient(ctx context.Context) (map[string]any, error) {
	headers := functions.Headers(ctx)
	geo, err := functions.Geolocation(headers)
	if err != nil {
		return nil, fmt.Errorf("read client location: %w", err)
	}

	return map[string]any{
		"ipAddress":     functions.IPAddress(headers),
		"city":          geo.City,
		"country":       geo.Country,
		"flag":          geo.Flag,
		"countryRegion": geo.CountryRegion,
		"region":        geo.Region,
		"latitude":      geo.Latitude,
		"longitude":     geo.Longitude,
		"postalCode":    geo.PostalCode,
	}, nil
}

// writeJSON emits one response body and logs an encoding failure the client can no longer see
func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)

	err := json.NewEncoder(w).Encode(payload)
	if err != nil {
		log.Printf("encode response: %v", err)
	}
}
