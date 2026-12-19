package cache

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// workloadService answers every request with a cached null, and records how
// each one was authenticated.
type workloadService struct {
	mu       sync.Mutex
	requests []string
}

func (s *workloadService) RoundTrip(req *http.Request) (*http.Response, error) {
	s.mu.Lock()
	s.requests = append(s.requests, req.URL.Host+" "+req.Header.Get("Authorization"))
	s.mu.Unlock()

	return mockResponse(http.StatusOK, "null", freshHeaders()), nil
}

// requireBearer checks that the service received one request for each token,
// in that order, each sent to Runtime Cache with the token as it is. Any other
// request, such as one that exchanges the token, fails the check.
func (s *workloadService) requireBearer(t *testing.T, tokens ...string) {
	t.Helper()

	want := make([]string, 0, len(tokens))
	for _, token := range tokens {
		want = append(want, "cache.test Bearer "+token)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	require.Equal(t, want, append([]string{}, s.requests...))
}

// workloadToken returns a token in the form of a Vercel OIDC token. name tells
// tokens with the same expiry apart.
func workloadToken(name string, expiresAt time.Time) string {
	payload := fmt.Sprintf(`{"sub":%q,"exp":%d}`, name, expiresAt.Unix())

	return "header." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".signature"
}

// validToken returns a workload token that outlasts the test.
func validToken(name string) string {
	return workloadToken(name, time.Now().Add(time.Hour))
}

// setWorkloadEnvironment configures New for a workload whose environment
// holds no request headers, only its Vercel OIDC token in variable.
func setWorkloadEnvironment(t *testing.T, variable, value string) {
	t.Helper()

	setTestEnvironment(t)
	t.Setenv("RUNTIME_CACHE_HEADERS", "")
	t.Setenv(variable, value)
}

// requestWithToken returns the request of a Vercel Function whose
// x-vercel-oidc-token header holds token, or has no such header when token is
// empty.
func requestWithToken(t *testing.T, token string) *http.Request {
	t.Helper()

	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://app.test/", nil)
	if token != "" {
		r.Header.Set("X-Vercel-Oidc-Token", token)
	}

	return r
}

func TestWorkloadIdentity(t *testing.T) {
	token := validToken("workload")
	setWorkloadEnvironment(t, "VERCEL_OIDC_TOKEN", token)
	service := new(workloadService)
	client, err := New(&ClientOptions{HTTPClient: &http.Client{Transport: service}})
	require.NoError(t, err)

	require.NoError(t, client.Set(t.Context(), "key", 42, nil))
	_, err = client.Get(t.Context(), "key", nil)
	require.NoError(t, err)
	require.NoError(t, client.Delete(t.Context(), "key", nil))
	require.NoError(t, client.ExpireTag(t.Context(), []string{"tag"}, nil))
	service.requireBearer(t, token, token, token, token)
}

func TestWorkloadIdentityReadsTheTokenForEveryOperation(t *testing.T) {
	first, second := validToken("first"), validToken("second")
	// The platform replaces the token in place while the workload runs.
	for name, replace := range map[string]func(t *testing.T, path, token string){
		"variable": func(t *testing.T, _, token string) {
			t.Helper()
			t.Setenv("VERCEL_OIDC_TOKEN", token)
		},
		"file": func(t *testing.T, path, token string) {
			t.Helper()
			t.Setenv("VERCEL_OIDC_TOKEN_FILE", path)
			require.NoError(t, os.WriteFile(path, []byte(token+"\n"), 0o600))
		},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "token")
			setWorkloadEnvironment(t, "VERCEL_OIDC_TOKEN", "")
			replace(t, path, first)
			service := new(workloadService)
			client, err := New(&ClientOptions{HTTPClient: &http.Client{Transport: service}})
			require.NoError(t, err)

			_, err = client.Get(t.Context(), "key", nil)
			require.NoError(t, err)
			replace(t, path, second)
			_, err = client.Get(t.Context(), "key", nil)
			require.NoError(t, err)
			service.requireBearer(t, first, second)
		})
	}
}

func TestWorkloadIdentityReportsAnUnusableToken(t *testing.T) {
	missingFile := filepath.Join(t.TempDir(), "token")
	for _, tc := range []struct{ name, variable, value string }{
		{"expired", "VERCEL_OIDC_TOKEN", workloadToken("workload", time.Now().Add(-time.Minute))},
		{"malformed", "VERCEL_OIDC_TOKEN", "not-a-token"},
		{"unreadable file", "VERCEL_OIDC_TOKEN_FILE", missingFile},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setWorkloadEnvironment(t, tc.variable, tc.value)
			service := new(workloadService)
			// The token may be in place by the time of the first operation, so
			// New accepts the workload.
			client, err := New(&ClientOptions{HTTPClient: &http.Client{Transport: service}})
			require.NoError(t, err)

			_, err = client.Get(t.Context(), "key", nil)
			require.ErrorContains(t, err, `authentication for operation "get" failed`)
			require.ErrorContains(t, err, tc.variable)
			require.NotErrorIs(t, err, ErrNotFound)
			if tc.variable == "VERCEL_OIDC_TOKEN" {
				require.NotContains(t, err.Error(), tc.value, "error exposes the token")
			}
			// An operation without a usable token sends nothing.
			service.requireBearer(t)
		})
	}
}

func TestWorkloadIdentityReadsATokenFileWrittenLater(t *testing.T) {
	token := validToken("workload")
	path := filepath.Join(t.TempDir(), "token")
	setWorkloadEnvironment(t, "VERCEL_OIDC_TOKEN_FILE", path)
	service := new(workloadService)
	client, err := New(&ClientOptions{HTTPClient: &http.Client{Transport: service}})
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(path, []byte(token), 0o600))
	_, err = client.Get(t.Context(), "key", nil)
	require.NoError(t, err)
	service.requireBearer(t, token)
}

func TestWorkloadIdentityRequiresAToken(t *testing.T) {
	for name, create := range map[string]func(t *testing.T) (*Client, error){
		"New": func(*testing.T) (*Client, error) { return New(nil) },
		"NewFromRequest": func(t *testing.T) (*Client, error) {
			t.Helper()

			return NewFromRequest(requestWithToken(t, ""), nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			setWorkloadEnvironment(t, "VERCEL_OIDC_TOKEN", "")
			_, err := create(t)
			var validation *ValidationError
			require.ErrorAs(t, err, &validation)
			require.Equal(t, "RUNTIME_CACHE_HEADERS", validation.Parameter)
			require.ErrorContains(t, err, "no Vercel OIDC token")
		})
	}
}

// The token of the workload is valid for other Vercel services, so the client
// refuses an endpoint that would receive it unencrypted.
func TestWorkloadIdentityRequiresHTTPS(t *testing.T) {
	for name, create := range map[string]func(t *testing.T) (*Client, error){
		"New": func(*testing.T) (*Client, error) { return New(nil) },
		"NewFromRequest": func(t *testing.T) (*Client, error) {
			t.Helper()

			return NewFromRequest(requestWithToken(t, validToken("request")), nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			setWorkloadEnvironment(t, "VERCEL_OIDC_TOKEN", validToken("workload"))
			t.Setenv("RUNTIME_CACHE_ENDPOINT", "http://cache.test/v1/suspense-cache/")
			_, err := create(t)
			var validation *ValidationError
			require.ErrorAs(t, err, &validation)
			require.Equal(t, "RUNTIME_CACHE_ENDPOINT", validation.Parameter)
			require.ErrorContains(t, err, "https")
		})
	}

	t.Run("configured headers", func(t *testing.T) {
		// The environment chooses these headers for the endpoint it names, so
		// an http endpoint stays usable, and gets no token.
		setWorkloadEnvironment(t, "VERCEL_OIDC_TOKEN", validToken("workload"))
		t.Setenv("RUNTIME_CACHE_ENDPOINT", "http://cache.test/v1/suspense-cache/")
		t.Setenv("RUNTIME_CACHE_HEADERS", "{}")
		transport := &mockTransport{t: t, handlers: []func(*http.Request) *http.Response{
			func(req *http.Request) *http.Response {
				require.Equal(t, "http", req.URL.Scheme)
				require.Empty(t, req.Header.Get("Authorization"))

				return mockResponse(http.StatusOK, "null", freshHeaders())
			},
		}}
		client, err := New(&ClientOptions{HTTPClient: &http.Client{Transport: transport}})
		require.NoError(t, err)

		_, err = client.Get(t.Context(), "key", nil)
		require.NoError(t, err)
		transport.assertDone()
	})
}

func TestConfiguredHeadersPrecedeWorkloadIdentity(t *testing.T) {
	for name, create := range map[string]func(t *testing.T, options *ClientOptions) (*Client, error){
		"New": func(_ *testing.T, options *ClientOptions) (*Client, error) { return New(options) },
		"NewFromRequest": func(t *testing.T, options *ClientOptions) (*Client, error) {
			t.Helper()

			return NewFromRequest(requestWithToken(t, validToken("request")), options)
		},
	} {
		t.Run(name, func(t *testing.T) {
			setWorkloadEnvironment(t, "VERCEL_OIDC_TOKEN", validToken("workload"))
			t.Setenv("RUNTIME_CACHE_HEADERS", `{"x-runtime-routing":"route"}`)
			transport := &mockTransport{t: t, handlers: []func(*http.Request) *http.Response{
				func(req *http.Request) *http.Response {
					require.Equal(t, "route", req.Header.Get("X-Runtime-Routing"))
					require.Empty(t, req.Header.Get("Authorization"), "client sent a token next to the configured headers")

					return mockResponse(http.StatusOK, "null", freshHeaders())
				},
			}}
			client, err := create(t, &ClientOptions{HTTPClient: &http.Client{Transport: transport}})
			require.NoError(t, err)

			_, err = client.Get(t.Context(), "key", nil)
			require.NoError(t, err)
			transport.assertDone()
		})
	}
}

func TestNewFromRequest(t *testing.T) {
	t.Run("uses the token of the request", func(t *testing.T) {
		token := validToken("request")
		// A deployed Vercel Function has no token in its environment. One that
		// is there, as in local development, is not the token of the request.
		setWorkloadEnvironment(t, "VERCEL_OIDC_TOKEN", validToken("environment"))
		service := new(workloadService)
		client, err := NewFromRequest(requestWithToken(t, " "+token+" "), &ClientOptions{HTTPClient: &http.Client{Transport: service}})
		require.NoError(t, err)

		_, err = client.Get(t.Context(), "key", nil)
		require.NoError(t, err)
		// The token was read when the client was created.
		t.Setenv("VERCEL_OIDC_TOKEN", validToken("later"))
		_, err = client.Get(t.Context(), "key", nil)
		require.NoError(t, err)
		service.requireBearer(t, token, token)
	})

	t.Run("needs no token in the environment", func(t *testing.T) {
		token := validToken("request")
		setWorkloadEnvironment(t, "VERCEL_OIDC_TOKEN", "")
		service := new(workloadService)
		client, err := NewFromRequest(requestWithToken(t, token), &ClientOptions{HTTPClient: &http.Client{Transport: service}})
		require.NoError(t, err)

		_, err = client.Get(t.Context(), "key", nil)
		require.NoError(t, err)
		service.requireBearer(t, token)
	})

	t.Run("falls back to the environment", func(t *testing.T) {
		token := validToken("environment")
		setWorkloadEnvironment(t, "VERCEL_OIDC_TOKEN", token)
		service := new(workloadService)
		client, err := NewFromRequest(requestWithToken(t, ""), &ClientOptions{HTTPClient: &http.Client{Transport: service}})
		require.NoError(t, err)

		_, err = client.Get(t.Context(), "key", nil)
		require.NoError(t, err)
		service.requireBearer(t, token)
	})

	t.Run("rejects a nil request", func(t *testing.T) {
		setTestEnvironment(t)
		_, err := NewFromRequest(nil, nil)
		var validation *ValidationError
		require.ErrorAs(t, err, &validation)
		require.Equal(t, "r", validation.Parameter)
	})
}

// The service refuses the token of a development environment, so local
// development reaches no cache. The client reports that as any other status.
func TestWorkloadIdentityReportsARefusedToken(t *testing.T) {
	setWorkloadEnvironment(t, "VERCEL_OIDC_TOKEN", validToken("development"))
	transport := &mockTransport{t: t, handlers: []func(*http.Request) *http.Response{
		func(*http.Request) *http.Response {
			return mockResponse(http.StatusForbidden, `{"error":{"code":"development_environment_not_supported"}}`, nil)
		},
	}}
	client, err := New(&ClientOptions{HTTPClient: &http.Client{Transport: transport}})
	require.NoError(t, err)

	_, err = client.Get(t.Context(), "key", nil)
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	require.Equal(t, http.StatusForbidden, apiErr.StatusCode)
	require.NotErrorIs(t, err, ErrNotFound)
	transport.assertDone()
}
