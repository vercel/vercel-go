// Command vercel runs a small Blob-backed HTTP API on Vercel using the platform OIDC credential
//
// The CI workflow exercises this deployment to prove that vercel-go/blob authenticates with a short-lived Vercel OIDC token instead of a long-lived read-write token
package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/vercel/vercel-go/blob"
)

const (
	// oidcTokenHeader carries the credential on every request Vercel routes to a function, which NewFromRequest reads
	oidcTokenHeader = "X-Vercel-Oidc-Token" // #nosec G101 -- not a credential
	// oidcTokenEnvironment holds the credential in a build or a local run, where NewFromRequest finds no request header
	oidcTokenEnvironment = "VERCEL_OIDC_TOKEN" // #nosec G101 -- not a credential
	// storeEnvironment names the store because an OIDC token does not embed one
	storeEnvironment = "BLOB_PRIVATE_STORE_ID"

	// storeAccess is fixed because this app only ever targets the private store
	storeAccess = blob.AccessPrivate

	// objectPrefix confines this app to one folder so it can never touch unrelated objects
	objectPrefix = "vercel-go/blob-oidc/"
	// maximumBodySize bounds an upload so one request cannot fill the store
	maximumBodySize = 1 << 20
	// blobTimeout bounds one Blob operation so a stuck call cannot hold the function open
	blobTimeout = 30 * time.Second
	// headerTimeout bounds how long a client may take to send its request headers
	headerTimeout = 10 * time.Second
)

// objectIDPattern keeps a request from addressing anything outside objectPrefix
var objectIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// objectServer creates a Blob client for every request, because each one carries its own OIDC credential
type objectServer struct {
	storeID string
}

func main() {
	// Read configuration once because it cannot change while the process runs
	storeID := strings.TrimSpace(os.Getenv(storeEnvironment))

	// Callers are authorized by Vercel Deployment Protection before a request reaches this process
	server := &objectServer{storeID: storeID}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", server.health)
	mux.HandleFunc("GET /object/{id}", server.getObject)
	mux.HandleFunc("POST /object/{id}", server.putObject)
	mux.HandleFunc("DELETE /object/{id}", server.deleteObject)

	port := os.Getenv("PORT")
	if port == "" {
		port = "3000"
	}

	// Vercel routes traffic to the port it assigns through the environment
	httpServer := &http.Server{
		Addr:              ":" + port,
		Handler:           mux,
		ReadHeaderTimeout: headerTimeout,
	}
	//nolint:gosec // G706: every value is quoted, so none of them can forge a log line
	log.Printf("listening on port %q for store %q with %q access", port, storeID, storeAccess)
	log.Fatal(httpServer.ListenAndServe())
}

// newClient authenticates with the credential Vercel put on this request, which is the point of this deployment: Vercel rotates it
//
// A local run has no request header to read, so the client falls back to VERCEL_OIDC_TOKEN
func (s *objectServer) newClient(w http.ResponseWriter, r *http.Request) (*blob.Client, bool) {
	client, err := blob.NewFromRequest(r, s.storeID, &blob.ClientOptions{Access: storeAccess})
	if err != nil {
		writeBlobError(w, err)
		return nil, false
	}

	return client, true
}

// oidcTokenSource reports where NewFromRequest finds the credential for a request, so a failure names the place to look
func oidcTokenSource(r *http.Request) string {
	if strings.TrimSpace(r.Header.Get(oidcTokenHeader)) != "" {
		return "request"
	}
	if strings.TrimSpace(os.Getenv(oidcTokenEnvironment)) != "" {
		return "environment"
	}

	return ""
}

// health reports the configuration a failing test needs to tell setup apart from authorization
func (s *objectServer) health(w http.ResponseWriter, r *http.Request) {
	// Naming where the credential came from is what tells a missing token apart from one read in the wrong place
	tokenSource := oidcTokenSource(r)

	writeJSON(w, http.StatusOK, map[string]any{
		"status":          "ok",
		"storeId":         s.storeID,
		"access":          string(storeAccess),
		"configured":      s.storeID != "",
		"oidcTokenSource": tokenSource,
		"commit":          os.Getenv("VERCEL_GIT_COMMIT_SHA"),
		"region":          os.Getenv("VERCEL_REGION"),
	})
}

// getObject returns the stored bytes so a caller can compare them with what it uploaded
func (s *objectServer) getObject(w http.ResponseWriter, r *http.Request) {
	pathname, ok := s.objectPathname(w, r)
	if !ok {
		return
	}
	client, ok := s.newClient(w, r)
	if !ok {
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), blobTimeout)
	defer cancel()

	// Read from origin because a test writes and reads the same pathname within seconds
	result, err := client.Get(ctx, pathname, &blob.GetOptions{SkipCache: true})
	if err != nil {
		writeBlobError(w, err)
		return
	}

	w.Header().Set("Content-Type", result.ContentType)
	w.Header().Set("X-Object-Pathname", pathname)
	w.Header().Set("X-Object-Etag", result.ETag)

	// The body is whatever a caller uploaded, so make sure no browser ever renders it
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", "attachment")
	w.WriteHeader(http.StatusOK)

	//nolint:gosec // G705: the response is served as a non-sniffed attachment and is never rendered
	_, err = w.Write(result.Data)
	if err != nil {
		//nolint:gosec // G706: the pathname matched objectIDPattern, so it cannot forge a log line
		log.Printf("write response body for %s: %v", pathname, err)
	}
}

// putObject creates or replaces one object
func (s *objectServer) putObject(w http.ResponseWriter, r *http.Request) {
	pathname, ok := s.objectPathname(w, r)
	if !ok {
		return
	}
	client, ok := s.newClient(w, r)
	if !ok {
		return
	}

	// Never buffer more than the documented maximum, whatever a caller sends
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maximumBodySize))
	if err != nil {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": err.Error()})
		return
	}

	contentType := r.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/octet-stream"
	}

	ctx, cancel := context.WithTimeout(r.Context(), blobTimeout)
	defer cancel()

	result, err := client.Put(ctx, pathname, body, &blob.PutOptions{
		ContentType:    contentType,
		AllowOverwrite: blob.OverwriteAllow,
	})
	if err != nil {
		writeBlobError(w, err)
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"pathname":    result.Pathname,
		"url":         result.URL,
		"downloadUrl": result.DownloadURL,
		"contentType": result.ContentType,
		"etag":        result.ETag,
		"size":        len(body),
	})
}

// deleteObject removes one object and stays successful when it was already gone
func (s *objectServer) deleteObject(w http.ResponseWriter, r *http.Request) {
	pathname, ok := s.objectPathname(w, r)
	if !ok {
		return
	}
	client, ok := s.newClient(w, r)
	if !ok {
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), blobTimeout)
	defer cancel()

	err := client.Delete(ctx, pathname, nil)
	if err != nil {
		writeBlobError(w, err)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// objectPathname validates the request before a client is created for it
func (s *objectServer) objectPathname(w http.ResponseWriter, r *http.Request) (string, bool) {
	// An OIDC token carries no store, so refuse early instead of failing inside the API call
	if s.storeID == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error": storeEnvironment + " is not set for this deployment",
		})
		return "", false
	}

	id := r.PathValue("id")
	if !objectIDPattern.MatchString(id) {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": "object id must match " + objectIDPattern.String(),
		})
		return "", false
	}

	return objectPrefix + id, true
}

// writeBlobError maps the library error categories onto the status a caller can assert on
func writeBlobError(w http.ResponseWriter, err error) {
	status := http.StatusBadGateway
	switch {
	case errors.Is(err, blob.ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, blob.ErrAccess):
		status = http.StatusForbidden
	case errors.Is(err, blob.ErrPreconditionFailed):
		status = http.StatusPreconditionFailed
	case errors.Is(err, blob.ErrRateLimited):
		status = http.StatusTooManyRequests
	case errors.Is(err, blob.ErrRequestAborted):
		status = http.StatusGatewayTimeout
	}

	// The message names the Blob service code, which is what makes an OIDC failure diagnosable
	log.Printf("blob operation failed with status %d: %v", status, err)
	writeJSON(w, status, map[string]any{"error": err.Error()})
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
