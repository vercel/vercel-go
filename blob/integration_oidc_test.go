//go:build oidc_test

package blob

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	// applicationURLEnvironment points at the deployment of testing/vercel built from the commit under test
	applicationURLEnvironment = "VERCEL_APP_URL"
	// expectedCommitEnvironment names the commit whose deployment the workflow resolved
	expectedCommitEnvironment = "EXPECTED_COMMIT_SHA"
	// githubOIDCTokenEnvironment carries the token GitHub issued to this workflow run
	githubOIDCTokenEnvironment = "GITHUB_OIDC_TOKEN" // #nosec G101 -- not a credential
	// trustedSourceHeader is how a Vercel trusted external source proves which workload it is
	trustedSourceHeader = "X-Vercel-Trusted-Oidc-Idp-Token" // #nosec G101 -- not a credential

	// applicationTimeout bounds one request to the deployment, including a cold start
	applicationTimeout = 60 * time.Second
)

// applicationHealth is the configuration report the deployment exposes
type applicationHealth struct {
	Status          string `json:"status"`
	StoreID         string `json:"storeId"`
	Access          string `json:"access"`
	Configured      bool   `json:"configured"`
	OIDCTokenSource string `json:"oidcTokenSource"`
	Commit          string `json:"commit"`
	Region          string `json:"region"`
}

// applicationObject is the metadata the deployment returns for a stored object
type applicationObject struct {
	Pathname    string `json:"pathname"`
	URL         string `json:"url"`
	DownloadURL string `json:"downloadUrl"`
	ContentType string `json:"contentType"`
	ETag        string `json:"etag"`
	Size        int    `json:"size"`
}

func TestOIDCDeploymentReportsItsConfiguration(t *testing.T) {
	ctx := applicationContext(t)

	var health applicationHealth
	status, _ := applicationJSON(t, ctx, http.MethodGet, "/health", nil, "", &health)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "ok", health.Status)

	// Both of these are deployment settings, so a failure here is configuration rather than a client bug
	require.True(t, health.Configured, "the deployment must set BLOB_PRIVATE_STORE_ID: an OIDC token does not embed a store")
	// A function reads its credential from the request, so an empty source means the app looked in the wrong place
	require.NotEmpty(t, health.OIDCTokenSource, "the deployment found no OIDC credential for the request")
	require.NotEmpty(t, health.StoreID)
	require.Equal(t, string(AccessPrivate), health.Access)

	// Confirm the deployment under test was built from the commit the workflow resolved
	expected := strings.TrimSpace(os.Getenv(expectedCommitEnvironment))
	if expected != "" && health.Commit != "" {
		require.Equal(t, expected, health.Commit, "the deployment was built from a different commit")
	}
}

func TestOIDCDeploymentStoresAndReadsAnObject(t *testing.T) {
	ctx := applicationContext(t)
	id := applicationObjectID(t)
	created := []byte(`{"source":"oidc","revision":1}`)

	// Create
	var object applicationObject
	status, _ := applicationJSON(t, ctx, http.MethodPost, "/object/"+id, created, "application/json", &object)
	require.Equal(t, http.StatusCreated, status, "the deployment could not write with its OIDC credential")
	deleteObjectOnCleanup(t, ctx, id)

	require.Contains(t, object.Pathname, id)
	require.NotEmpty(t, object.URL)
	require.NotEmpty(t, object.ETag)
	require.Equal(t, len(created), object.Size)
	require.Equal(t, "application/json", object.ContentType)

	// Read
	status, body, headers := applicationRequest(t, ctx, http.MethodGet, "/object/"+id, nil, "")
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, created, body)
	require.Contains(t, headers.Get("Content-Type"), "application/json")
	require.Equal(t, object.Pathname, headers.Get("X-Object-Pathname"))

	// Update
	updated := []byte("the second revision replaces the first")
	status, _ = applicationJSON(t, ctx, http.MethodPost, "/object/"+id, updated, "text/plain", &object)
	require.Equal(t, http.StatusCreated, status)
	require.Equal(t, len(updated), object.Size)

	status, body, _ = applicationRequest(t, ctx, http.MethodGet, "/object/"+id, nil, "")
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, updated, body)

	// Delete
	status, _, _ = applicationRequest(t, ctx, http.MethodDelete, "/object/"+id, nil, "")
	require.Equal(t, http.StatusNoContent, status)

	status, _, _ = applicationRequest(t, ctx, http.MethodGet, "/object/"+id, nil, "")
	require.Equal(t, http.StatusNotFound, status)
}

func TestOIDCDeploymentReportsMissingObjects(t *testing.T) {
	ctx := applicationContext(t)

	// A read of something never written must be a plain miss rather than an authorization failure
	status, body, _ := applicationRequest(t, ctx, http.MethodGet, "/object/"+applicationObjectID(t), nil, "")
	require.Equal(t, http.StatusNotFound, status, "response: %s", body)
}

func TestOIDCDeploymentRejectsInvalidObjectIDs(t *testing.T) {
	ctx := applicationContext(t)

	// The deployment confines itself to one folder of the store
	status, _, _ := applicationRequest(t, ctx, http.MethodGet, "/object/"+strings.Repeat("a", 200), nil, "")
	require.Equal(t, http.StatusBadRequest, status)
}

func TestOIDCDeploymentIsNotReachableWithoutATrustedToken(t *testing.T) {
	if githubOIDCToken() == "" {
		// Without a workload token there is no protected deployment to probe, only a local process
		t.Skipf("%s is not set", githubOIDCTokenEnvironment)
	}

	ctx := applicationContext(t)
	id := applicationObjectID(t)

	// Deployment Protection has to stop a caller that cannot prove which workload it is
	for _, method := range []string{http.MethodPost, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			for _, token := range []string{"", "not-a-real-token"} {
				status, _, headers := applicationRequestAs(t, ctx, method, "/object/"+id, []byte("denied"), "text/plain", token)
				require.NotContains(t, []int{http.StatusOK, http.StatusCreated, http.StatusNoContent}, status,
					"the deployment served an untrusted %s as %q", method, headers.Get("Content-Type"))
			}
		})
	}

	// Nothing was written, so the object never came into existence
	status, _, _ := applicationRequest(t, ctx, http.MethodGet, "/object/"+id, nil, "")
	require.Equal(t, http.StatusNotFound, status)
}

// applicationBaseURL fails loudly because a missing URL means the OIDC deployment was never reached
func applicationBaseURL(t *testing.T) string {
	t.Helper()

	value := strings.TrimSpace(os.Getenv(applicationURLEnvironment))
	require.NotEmpty(t, value, "%s must point at the deployed testing/vercel app", applicationURLEnvironment)
	if !strings.HasPrefix(value, "http://") && !strings.HasPrefix(value, "https://") {
		value = "https://" + value
	}

	return strings.TrimRight(value, "/")
}

// applicationContext bounds every request one test makes to the deployment
func applicationContext(t *testing.T) context.Context {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 5*applicationTimeout)
	t.Cleanup(cancel)

	return ctx
}

// applicationRequest sends one request carrying the credential the workflow was issued
func applicationRequest(t *testing.T, ctx context.Context, method string, path string, body []byte, contentType string) (int, []byte, http.Header) {
	t.Helper()

	status, responseBody, headers := applicationRequestAs(t, ctx, method, path, body, contentType, githubOIDCToken())

	// A trusted caller reaches the app, so a redirect to SSO or a challenge is a misconfiguration rather than an app failure
	refused := status == http.StatusUnauthorized || (status >= http.StatusMultipleChoices && status < http.StatusBadRequest)
	if refused && !json.Valid(responseBody) {
		require.Fail(t, "Deployment Protection rejected a trusted request",
			"add this workflow as a trusted external source on the Vercel project: %d to %q", status, headers.Get("Location"))
	}

	return status, responseBody, headers
}

// githubOIDCToken returns the workflow credential, which is empty outside a workflow run
func githubOIDCToken() string {
	return strings.TrimSpace(os.Getenv(githubOIDCTokenEnvironment))
}

// applicationRequestAs sends one request to the deployment with the given credential
func applicationRequestAs(t *testing.T, ctx context.Context, method string, path string, body []byte, contentType string, token string) (int, []byte, http.Header) {
	t.Helper()

	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, applicationBaseURL(t)+path, reader)
	require.NoError(t, err)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}

	// Vercel verifies this at the edge against its trusted sources, before the app ever sees it
	if token != "" {
		req.Header.Set(trustedSourceHeader, token)
	}

	// Deployment Protection turns an untrusted caller away with a redirect to SSO, and following it would report that page instead of the refusal
	client := &http.Client{
		Timeout: applicationTimeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	res, err := client.Do(req)
	require.NoError(t, err)
	//nolint:errcheck // The body is fully consumed before this returns
	defer res.Body.Close()

	responseBody, err := io.ReadAll(res.Body)
	require.NoError(t, err)

	return res.StatusCode, responseBody, res.Header.Clone()
}

// applicationJSON sends one request and decodes the JSON response the deployment returns
func applicationJSON(t *testing.T, ctx context.Context, method string, path string, body []byte, contentType string, output any) (int, []byte) {
	t.Helper()

	status, responseBody, _ := applicationRequest(t, ctx, method, path, body, contentType)
	err := json.Unmarshal(responseBody, output)
	require.NoError(t, err, "response was not JSON: %s", responseBody)

	return status, responseBody
}

// applicationObjectID keeps concurrent runs from writing over each other
func applicationObjectID(t *testing.T) string {
	t.Helper()

	var random [8]byte
	_, err := rand.Read(random[:])
	require.NoError(t, err)

	return "oidc-" + hex.EncodeToString(random[:])
}

// deleteObjectOnCleanup removes an object even when the test that created it fails
func deleteObjectOnCleanup(t *testing.T, ctx context.Context, id string) {
	t.Helper()

	// Cleanup runs after the test context is canceled, so the deletion must not inherit that cancellation
	detached := context.WithoutCancel(ctx)
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(detached, applicationTimeout)
		defer cancel()

		status, body, _ := applicationRequest(t, cleanupCtx, http.MethodDelete, "/object/"+id, nil, "")
		if status != http.StatusNoContent {
			t.Logf("cleanup of %s returned %d: %s", id, status, body)
		}
	})
}
