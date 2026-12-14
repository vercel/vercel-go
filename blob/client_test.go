package blob

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type mockTransport struct {
	t        *testing.T
	mu       sync.Mutex
	handlers []func(*http.Request) *http.Response
	calls    int
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type trackingReadCloser struct {
	reader     io.Reader
	closeErr   error
	readCalls  int
	closeCalls int
}

func (r *trackingReadCloser) Read(buffer []byte) (int, error) {
	r.readCalls++
	//nolint:wrapcheck // Test readers must preserve source sentinel errors
	return r.reader.Read(buffer)
}

func (r *trackingReadCloser) Close() error {
	r.closeCalls++
	return r.closeErr
}

type countingReader struct {
	reader    io.Reader
	readCalls int
	bytesRead int
}

func (r *countingReader) Read(buffer []byte) (int, error) {
	r.readCalls++
	readCount, err := r.reader.Read(buffer)
	r.bytesRead += readCount
	//nolint:wrapcheck // Test readers must preserve source sentinel errors
	return readCount, err
}

type partialErrorReader struct {
	data []byte
	err  error
	done bool
}

func (r *partialErrorReader) Read(buffer []byte) (int, error) {
	if r.done {
		return 0, io.EOF
	}

	r.done = true
	readCount := copy(buffer, r.data)
	return readCount, r.err
}

type testContextKey struct{}

var storeIDSink string

func (m *mockTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	m.t.Helper()

	m.mu.Lock()
	defer m.mu.Unlock()
	require.Less(m.t, m.calls, len(m.handlers), "unexpected request %s %s", req.Method, req.URL)

	handler := m.handlers[m.calls]
	m.calls++
	return handler(req), nil
}

func (m *mockTransport) assertDone() {
	m.t.Helper()

	m.mu.Lock()
	defer m.mu.Unlock()
	require.Equal(m.t, len(m.handlers), m.calls)
}

func newMockClient(t *testing.T, handlers ...func(*http.Request) *http.Response) (*Client, *mockTransport) {
	t.Helper()

	return newMockClientWithAccess(t, AccessPublic, handlers...)
}

// newMockClientWithAccess addresses a store of the given class, which every write header and object domain follows
func newMockClientWithAccess(t *testing.T, access Access, handlers ...func(*http.Request) *http.Response) (*Client, *mockTransport) {
	t.Helper()

	transport := &mockTransport{t: t, handlers: handlers}
	client, err := NewFromToken(
		// #nosec G101 -- not a secret
		"vercel_blob_rw_storeid_secret",
		&ClientOptions{
			Access:     access,
			HTTPClient: &http.Client{Transport: transport},
			APIURL:     "https://api.example.test/blob",
		},
	)
	require.NoError(t, err)

	return client, transport
}

// newIncomingOIDCRequest builds the request a Vercel Function receives, carrying the OIDC token header only when token is set
func newIncomingOIDCRequest(t *testing.T, token string) *http.Request {
	t.Helper()

	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
	if token != "" {
		r.Header.Set("X-Vercel-Oidc-Token", token)
	}

	return r
}

func mockResponse(statusCode int, body string, headers http.Header) *http.Response {
	if headers == nil {
		headers = http.Header{}
	}

	return &http.Response{
		StatusCode: statusCode,
		Status:     http.StatusText(statusCode),
		Header:     headers,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestNewUsesInjectedHTTPClientAndToken(t *testing.T) {
	tokenCalls := 0
	transport := &mockTransport{t: t}
	transport.handlers = []func(*http.Request) *http.Response{
		func(req *http.Request) *http.Response {
			require.Equal(t, "Bearer rotating-token", req.Header.Get("Authorization"))
			require.Equal(t, "oidcstore", req.Header.Get("X-Vercel-Blob-Store-Id"))
			require.Equal(t, apiVersion, req.Header.Get("X-Api-Version"))
			require.Equal(t, "0", req.Header.Get("X-Api-Blob-Request-Attempt"))
			require.Equal(t, userAgent, req.Header.Get("User-Agent"))
			require.Regexp(t, `^oidcstore:\d+(?::[0-9a-f]{16})?$`, req.Header.Get("X-Api-Blob-Request-Id"))
			return mockResponse(http.StatusOK, `{"blobs":[],"cursor":"","hasMore":false}`, nil)
		},
	}

	client, err := NewFromTokenSource(
		func(_ context.Context) (string, error) {
			tokenCalls++
			return "rotating-token", nil
		},
		&NewFromTokenSourceOptions{
			ClientOptions: ClientOptions{
				HTTPClient: &http.Client{Transport: transport},
				APIURL:     "https://api.example.test/blob",
			},
			StoreID: "store_oidcstore",
		},
	)
	require.NoError(t, err)

	_, err = client.List(t.Context(), nil)
	require.NoError(t, err)
	require.Equal(t, 1, tokenCalls)
	transport.assertDone()
}

func TestBuildUserAgentPicksTheVersionOfThisModule(t *testing.T) {
	// Spell the path out instead of using modulePath, so a wrong constant fails every case
	const blobModulePath = "github.com/vercel/vercel-go/blob"
	platform := fmt.Sprintf(" (go/%s; %s/%s)", strings.TrimPrefix(runtime.Version(), "go"), runtime.GOOS, runtime.GOARCH)

	tests := []struct {
		name    string
		info    *debug.BuildInfo
		version string
	}{
		{name: "no build information", info: nil, version: "(devel)"},
		{
			name:    "released dependency",
			info:    &debug.BuildInfo{Deps: []*debug.Module{{Path: blobModulePath, Version: "v0.3.0"}}},
			version: "v0.3.0",
		},
		{
			name:    "pseudo-version dependency",
			info:    &debug.BuildInfo{Deps: []*debug.Module{{Path: blobModulePath, Version: "v0.0.0-20261014120000-abcdef123456"}}},
			version: "v0.0.0-20261014120000-abcdef123456",
		},
		{
			name:    "local replacement",
			info:    &debug.BuildInfo{Deps: []*debug.Module{{Path: blobModulePath, Version: "v0.0.0", Replace: &debug.Module{Path: "../.."}}}},
			version: "(devel)",
		},
		{
			name:    "versioned replacement",
			info:    &debug.BuildInfo{Deps: []*debug.Module{{Path: blobModulePath, Version: "v0.3.0", Replace: &debug.Module{Path: "github.com/example/blob", Version: "v0.3.1"}}}},
			version: "v0.3.1",
		},
		{
			name:    "main module",
			info:    &debug.BuildInfo{Main: debug.Module{Path: blobModulePath, Version: "v0.3.1-0.20261014120000-abcdef123456+dirty"}},
			version: "v0.3.1-0.20261014120000-abcdef123456+dirty",
		},
		{
			// The repository root is not a module, so neither it nor a sibling module stands in for this one
			name: "only other vercel-go modules",
			info: &debug.BuildInfo{Deps: []*debug.Module{
				{Path: "github.com/vercel/vercel-go", Version: "v1.0.0"},
				{Path: "github.com/vercel/vercel-go/functions", Version: "v0.2.0"},
			}},
			version: "(devel)",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, "vercel-go/blob/"+test.version+platform, buildUserAgent(test.info))
		})
	}
}

func TestNewValidatesClientOptions(t *testing.T) {
	tests := []struct {
		name      string
		options   ClientOptions
		parameter string
		errorText string
	}{
		{name: "unknown access", options: ClientOptions{Access: "unlisted"}, parameter: "ClientOptions.Access", errorText: `access must be "public" or "private"`},
		{name: "malformed API URL", options: ClientOptions{APIURL: "https://%"}, parameter: "ClientOptions.APIURL", errorText: "parse API URL"},
		{name: "relative API URL", options: ClientOptions{APIURL: "/api/blob"}, parameter: "ClientOptions.APIURL", errorText: "API URL must be absolute"},
		{name: "unsupported API URL scheme", options: ClientOptions{APIURL: "ftp://api.example.test/blob"}, parameter: "ClientOptions.APIURL", errorText: "API URL scheme must be http or https"},
		{name: "API URL query", options: ClientOptions{APIURL: "https://api.example.test/blob?x=1"}, parameter: "ClientOptions.APIURL", errorText: "API URL cannot contain a query or fragment"},
		{name: "API URL fragment", options: ClientOptions{APIURL: "https://api.example.test/blob#fragment"}, parameter: "ClientOptions.APIURL", errorText: "API URL cannot contain a query or fragment"},
	}

	// Every constructor shares the client options, so each one has to reject the same mistakes
	constructors := map[string]func(options *ClientOptions) (*Client, error){
		"NewFromEnv": NewFromEnv,
		"NewFromToken": func(options *ClientOptions) (*Client, error) {
			// #nosec G101 -- not a secret
			return NewFromToken("vercel_blob_rw_storeid_secret", options)
		},
		"NewFromTokenSource": func(options *ClientOptions) (*Client, error) {
			source := func(context.Context) (string, error) {
				return "source-token", nil
			}
			return NewFromTokenSource(source, &NewFromTokenSourceOptions{ClientOptions: *options, StoreID: "storeid"})
		},
		"NewFromRequest": func(options *ClientOptions) (*Client, error) {
			return NewFromRequest(newIncomingOIDCRequest(t, "oidc-token"), "storeid", options)
		},
	}

	for constructorName, constructor := range constructors {
		for _, test := range tests {
			t.Run(constructorName+"/"+test.name, func(t *testing.T) {
				// Reject invalid configuration during construction
				client, err := constructor(&test.options)

				require.Nil(t, client)
				require.ErrorContains(t, err, test.errorText)
				require.ErrorIs(t, err, ErrInvalidInput)

				// Every rejected input names the field at fault
				var validationErr *ValidationError
				require.ErrorAs(t, err, &validationErr)
				require.Equal(t, test.parameter, validationErr.Parameter)
			})
		}
	}
}

func TestNewAppliesDefaultsAndNormalization(t *testing.T) {
	// Defaults are what the options were not given, so an ambient credential must not stand in for one
	withoutEnvironmentOIDCCredential(t)
	t.Setenv(tokenEnvironment, "")

	// Every constructor reads a nil options pointer as the zero struct, which addresses a public store through the production endpoint
	constructors := map[string]func() (*Client, error){
		"NewFromEnv": func() (*Client, error) {
			return NewFromEnv(nil)
		},
		"NewFromToken": func() (*Client, error) {
			// #nosec G101 -- not a secret
			return NewFromToken("vercel_blob_rw_storeid_secret", nil)
		},
		"NewFromTokenSource": func() (*Client, error) {
			return NewFromTokenSource(func(context.Context) (string, error) {
				return "source-token", nil
			}, nil)
		},
		"NewFromRequest": func() (*Client, error) {
			return NewFromRequest(newIncomingOIDCRequest(t, "oidc-token"), "storeid", nil)
		},
	}
	for name, constructor := range constructors {
		t.Run(name, func(t *testing.T) {
			client, err := constructor()
			require.NoError(t, err)
			require.Equal(t, defaultAPIURL, client.APIURL())
			require.Equal(t, AccessPublic, client.Access())
			require.Same(t, http.DefaultClient, client.httpClient)
		})
	}

	// An empty Access is the zero value too, so it selects the default rather than being rejected
	emptyAccessClient, err := NewFromEnv(&ClientOptions{})
	require.NoError(t, err)
	require.Equal(t, AccessPublic, emptyAccessClient.Access())

	// Verify explicit values are normalized once
	client, err := NewFromToken(
		// #nosec G101 -- not a secret
		"  vercel_blob_rw_tokenstore_secret  ",
		&ClientOptions{
			Access: AccessPrivate,
			APIURL: "https://api.example.test/blob///",
		},
	)
	require.NoError(t, err)
	require.Equal(t, "tokenstore", client.StoreID(), "a read-write token names the store it addresses")
	require.Equal(t, "https://api.example.test/blob", client.APIURL())
	require.Equal(t, AccessPrivate, client.Access())
	require.Equal(t, "vercel_blob_rw_tokenstore_secret", client.staticToken)

	// A configured store ID accepts either spelling Vercel uses for it
	sourceClient, err := NewFromTokenSource(
		func(context.Context) (string, error) {
			return "source-token", nil
		},
		&NewFromTokenSourceOptions{StoreID: "  store_sourcestore  "},
	)
	require.NoError(t, err)
	require.Equal(t, "sourcestore", sourceClient.StoreID())

	oidcClient, err := NewFromRequest(newIncomingOIDCRequest(t, "oidc-token"), "  store_oidcstore  ", nil)
	require.NoError(t, err)
	require.Equal(t, "oidcstore", oidcClient.StoreID())
}

func TestNewFromTokenRequiresAToken(t *testing.T) {
	// An explicit credential never falls back to the environment, so a blank one is a mistake to report
	// #nosec G101 -- not a secret
	t.Setenv(tokenEnvironment, "vercel_blob_rw_envstore_secret")

	for _, token := range []string{"", "  "} {
		client, err := NewFromToken(token, nil)

		require.Nil(t, client)
		require.ErrorIs(t, err, ErrInvalidInput)
		var validationErr *ValidationError
		require.ErrorAs(t, err, &validationErr)
		require.Equal(t, "token", validationErr.Parameter)
	}
}

func TestNewFromTokenSourceRequiresASource(t *testing.T) {
	client, err := NewFromTokenSource(nil, &NewFromTokenSourceOptions{StoreID: "storeid"})

	require.Nil(t, client)
	require.ErrorIs(t, err, ErrInvalidInput)
	var validationErr *ValidationError
	require.ErrorAs(t, err, &validationErr)
	require.Equal(t, "source", validationErr.Parameter)
}

func TestTokenSourcesNeedAStoreForTokensThatNameNone(t *testing.T) {
	t.Run("a token naming no store without StoreID", func(t *testing.T) {
		// The source has not run when the client is created, so the missing store is only reported once it returns a token that cannot supply one
		transport := &mockTransport{t: t}
		client, err := NewFromTokenSource(
			func(context.Context) (string, error) {
				return "oidc-token", nil
			},
			&NewFromTokenSourceOptions{
				ClientOptions: ClientOptions{
					HTTPClient: &http.Client{Transport: transport},
					APIURL:     "https://api.example.test/blob",
				},
			},
		)
		require.NoError(t, err)

		_, err = client.List(t.Context(), nil)
		require.ErrorIs(t, err, ErrInvalidInput)
		var validationErr *ValidationError
		require.ErrorAs(t, err, &validationErr)
		require.Equal(t, "NewFromTokenSourceOptions.StoreID", validationErr.Parameter)
		transport.assertDone()
	})

	t.Run("a read-write token without StoreID", func(t *testing.T) {
		// A read-write token names its own store, so every request addresses the store of the token the source returned
		transport := &mockTransport{t: t, handlers: []func(*http.Request) *http.Response{
			func(req *http.Request) *http.Response {
				require.Equal(t, "Bearer vercel_blob_rw_sourcestore_secret", req.Header.Get("Authorization"))
				require.Regexp(t, `^sourcestore:\d+`, req.Header.Get("X-Api-Blob-Request-Id"))
				return mockResponse(http.StatusOK, `{"blobs":[]}`, nil)
			},
			func(req *http.Request) *http.Response {
				require.Equal(t, "sourcestore.public.blob.vercel-storage.com", req.URL.Host)
				return mockResponse(http.StatusOK, "data", nil)
			},
		}}
		client, err := NewFromTokenSource(
			func(context.Context) (string, error) {
				// #nosec G101 -- not a secret
				return "vercel_blob_rw_sourcestore_secret", nil
			},
			&NewFromTokenSourceOptions{
				ClientOptions: ClientOptions{
					HTTPClient: &http.Client{Transport: transport},
					APIURL:     "https://api.example.test/blob",
				},
			},
		)
		require.NoError(t, err)
		require.Empty(t, client.StoreID(), "the store is read from each token rather than fixed at construction")

		_, err = client.List(t.Context(), nil)
		require.NoError(t, err)
		downloaded, err := client.Get(t.Context(), "a.txt", nil)
		require.NoError(t, err)
		require.Equal(t, []byte("data"), downloaded.Data)
		transport.assertDone()
	})
}

func TestNewFromRequest(t *testing.T) {
	t.Run("the request header is read once", func(t *testing.T) {
		// The header carries the credential the platform issued for this request, so it wins over the environment and outlives later changes to the request
		t.Setenv(oidcTokenEnvironment, "oidc-environment")
		// #nosec G101 -- not a secret
		t.Setenv(tokenEnvironment, "vercel_blob_rw_tokenstore_secret")
		transport := &mockTransport{t: t, handlers: []func(*http.Request) *http.Response{
			func(req *http.Request) *http.Response {
				require.Equal(t, "Bearer oidc-header", req.Header.Get("Authorization"))
				require.Equal(t, "oidcstore", req.Header.Get("X-Vercel-Blob-Store-Id"))
				require.Regexp(t, `^oidcstore:\d+`, req.Header.Get("X-Api-Blob-Request-Id"))
				return mockResponse(http.StatusOK, `{"blobs":[]}`, nil)
			},
			func(req *http.Request) *http.Response {
				require.Equal(t, "Bearer oidc-header", req.Header.Get("Authorization"))
				return mockResponse(http.StatusOK, `{"blobs":[]}`, nil)
			},
		}}
		r := newIncomingOIDCRequest(t, "oidc-header")
		client, err := NewFromRequest(r, "store_oidcstore", &ClientOptions{
			HTTPClient: &http.Client{Transport: transport},
			APIURL:     "https://api.example.test/blob",
		})
		require.NoError(t, err)
		require.Equal(t, "oidcstore", client.StoreID())
		require.Nil(t, client.tokenSource, "neither environment credential was adopted")

		_, err = client.List(t.Context(), nil)
		require.NoError(t, err)
		r.Header.Set("X-Vercel-Oidc-Token", "oidc-changed")
		_, err = client.List(t.Context(), nil)
		require.NoError(t, err)
		transport.assertDone()
	})

	t.Run("local development falls back to the environment", func(t *testing.T) {
		// Without the header the token comes from VERCEL_OIDC_TOKEN, which Vercel refreshes in place, so every request reads it again
		t.Setenv(oidcTokenEnvironment, "oidc-one")
		transport := &mockTransport{t: t, handlers: []func(*http.Request) *http.Response{
			func(req *http.Request) *http.Response {
				require.Equal(t, "Bearer oidc-one", req.Header.Get("Authorization"))
				require.Equal(t, "oidcstore", req.Header.Get("X-Vercel-Blob-Store-Id"))
				return mockResponse(http.StatusOK, `{"blobs":[]}`, nil)
			},
			func(req *http.Request) *http.Response {
				require.Equal(t, "Bearer oidc-two", req.Header.Get("Authorization"))
				return mockResponse(http.StatusOK, `{"blobs":[]}`, nil)
			},
		}}
		client, err := NewFromRequest(newIncomingOIDCRequest(t, ""), "oidcstore", &ClientOptions{
			HTTPClient: &http.Client{Transport: transport},
			APIURL:     "https://api.example.test/blob",
		})
		require.NoError(t, err)

		_, err = client.List(t.Context(), nil)
		require.NoError(t, err)
		t.Setenv(oidcTokenEnvironment, "oidc-two")
		_, err = client.List(t.Context(), nil)
		require.NoError(t, err)
		transport.assertDone()
	})

	tests := []struct {
		name        string
		request     *http.Request
		storeID     string
		environment string
		parameter   string
	}{
		{name: "nil request", storeID: "oidcstore", environment: "oidc-environment", parameter: "r"},
		{name: "empty store ID", request: newIncomingOIDCRequest(t, "oidc-header"), parameter: "storeID"},
		{name: "blank store ID", request: newIncomingOIDCRequest(t, "oidc-header"), storeID: "  ", parameter: "storeID"},
		{name: "store prefix alone", request: newIncomingOIDCRequest(t, "oidc-header"), storeID: "store_", parameter: "storeID"},
		{name: "no token anywhere", request: newIncomingOIDCRequest(t, ""), storeID: "oidcstore", parameter: "r"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// An OIDC token embeds no store and lives only in the request or the environment, so construction fails without either
			t.Setenv(oidcTokenEnvironment, test.environment)
			client, err := NewFromRequest(test.request, test.storeID, nil)

			require.Nil(t, client)
			require.ErrorIs(t, err, ErrInvalidInput)
			var validationErr *ValidationError
			require.ErrorAs(t, err, &validationErr)
			require.Equal(t, test.parameter, validationErr.Parameter)
		})
	}
}

func TestTokenSourcesResolveForEveryRequest(t *testing.T) {
	// Capture the context and rotate the credential between requests
	tokens := []string{"first-token", "second-token"}
	tokenCalls := 0
	contextValue := "request-context"
	transport := &mockTransport{t: t}
	transport.handlers = []func(*http.Request) *http.Response{
		func(req *http.Request) *http.Response {
			require.Equal(t, "Bearer first-token", req.Header.Get("Authorization"))
			return mockResponse(http.StatusOK, `{"blobs":[]}`, nil)
		},
		func(req *http.Request) *http.Response {
			require.Equal(t, "Bearer second-token", req.Header.Get("Authorization"))
			return mockResponse(http.StatusOK, `{"blobs":[]}`, nil)
		},
	}
	client, err := NewFromTokenSource(
		func(ctx context.Context) (string, error) {
			require.Equal(t, contextValue, ctx.Value(testContextKey{}))
			token := tokens[tokenCalls]
			tokenCalls++
			return token, nil
		},
		&NewFromTokenSourceOptions{
			ClientOptions: ClientOptions{
				HTTPClient: &http.Client{Transport: transport},
				APIURL:     "https://api.example.test/blob",
			},
			StoreID: "storeid",
		},
	)
	require.NoError(t, err)
	ctx := context.WithValue(t.Context(), testContextKey{}, contextValue)

	// Exercise two operations through the same client
	_, err = client.List(ctx, nil)
	require.NoError(t, err)
	_, err = client.List(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, 2, tokenCalls)
	transport.assertDone()
}

func TestTokenResolutionFallbacksAndFailures(t *testing.T) {
	t.Run("environment token is resolved once", func(t *testing.T) {
		// A read-write token is a fixed secret naming a fixed store, so a client keeps the one it was created with
		// #nosec G101 -- not a secret
		t.Setenv(tokenEnvironment, "vercel_blob_rw_envstore_one")
		client, transport := newClientWithoutStaticToken(t, "Bearer vercel_blob_rw_envstore_one", "Bearer vercel_blob_rw_envstore_one")
		require.Equal(t, "envstore", client.StoreID(), "the store comes from the environment token")
		_, err := client.List(t.Context(), nil)
		require.NoError(t, err)

		// Replacing it in the environment cannot move a client onto another store behind its caller
		// #nosec G101 -- not a secret
		t.Setenv(tokenEnvironment, "vercel_blob_rw_otherstore_two")
		_, err = client.List(t.Context(), nil)
		require.NoError(t, err)
		require.Equal(t, "envstore", client.StoreID())
		transport.assertDone()
	})

	t.Run("explicit token ignores the environment", func(t *testing.T) {
		// NewFromToken never falls back to process state, so the token it was given addresses its own store
		// #nosec G101 -- not a secret
		t.Setenv(tokenEnvironment, "vercel_blob_rw_envstore_secret")
		transport := &mockTransport{t: t, handlers: []func(*http.Request) *http.Response{
			func(req *http.Request) *http.Response {
				require.Equal(t, "Bearer vercel_blob_rw_tokenstore_secret", req.Header.Get("Authorization"))
				require.Equal(t, "tokenstore", req.Header.Get("X-Vercel-Blob-Store-Id"))
				return mockResponse(http.StatusOK, `{"blobs":[]}`, nil)
			},
		}}
		client, err := NewFromToken(
			// #nosec G101 -- not a secret
			"vercel_blob_rw_tokenstore_secret",
			&ClientOptions{
				HTTPClient: &http.Client{Transport: transport},
				APIURL:     "https://api.example.test/blob",
			},
		)
		require.NoError(t, err)

		_, err = client.List(t.Context(), nil)
		require.NoError(t, err)
		transport.assertDone()
	})

	t.Run("token source error", func(t *testing.T) {
		// Preserve the source error and avoid the transport
		sourceErr := errors.New("source failed")
		client, transport := newClientWithTokenSource(t, func(context.Context) (string, error) {
			return "", sourceErr
		})
		_, err := client.List(t.Context(), nil)

		require.ErrorIs(t, err, sourceErr)
		transport.assertDone()
	})

	t.Run("blank token source", func(t *testing.T) {
		// Reject blank resolved credentials before transport
		client, transport := newClientWithTokenSource(t, func(context.Context) (string, error) {
			return "  ", nil
		})
		_, err := client.List(t.Context(), nil)

		require.ErrorContains(t, err, "no token found")
		transport.assertDone()
	})

	t.Run("missing environment token", func(t *testing.T) {
		// Reject an absent process credential before transport
		t.Setenv(tokenEnvironment, "")
		client, transport := newClientWithoutStaticToken(t)
		_, err := client.List(t.Context(), nil)

		require.ErrorIs(t, err, errNoToken)
		transport.assertDone()
	})
}

func TestEnvironmentCredentialsPreferVercelOIDC(t *testing.T) {
	t.Run("OIDC pair wins over a read-write token", func(t *testing.T) {
		// Authenticate with the short-lived platform credential even though a read-write token is available
		t.Setenv(storeIDEnvironment, "store_environmentstore")
		t.Setenv(oidcTokenEnvironment, "oidc-one")
		// #nosec G101 -- not a secret
		t.Setenv(tokenEnvironment, "vercel_blob_rw_environmentstore_secret")
		transport := &mockTransport{t: t, handlers: []func(*http.Request) *http.Response{
			func(req *http.Request) *http.Response {
				require.Equal(t, "Bearer oidc-one", req.Header.Get("Authorization"))
				require.Equal(t, "environmentstore", req.Header.Get("X-Vercel-Blob-Store-Id"))
				return mockResponse(http.StatusOK, `{"blobs":[]}`, nil)
			},
			func(req *http.Request) *http.Response {
				require.Equal(t, "Bearer oidc-two", req.Header.Get("Authorization"))
				return mockResponse(http.StatusOK, `{"blobs":[]}`, nil)
			},
		}}
		client, err := NewFromEnv(&ClientOptions{
			HTTPClient: &http.Client{Transport: transport},
			APIURL:     "https://api.example.test/blob",
		})
		require.NoError(t, err)
		require.Equal(t, "environmentstore", client.StoreID())

		// The platform refreshes the credential in place, so every request reads it again
		_, err = client.List(t.Context(), nil)
		require.NoError(t, err)
		t.Setenv(oidcTokenEnvironment, "oidc-two")
		_, err = client.List(t.Context(), nil)
		require.NoError(t, err)
		transport.assertDone()
	})

	t.Run("explicit configuration wins", func(t *testing.T) {
		// A caller that passed a credential is never moved onto the platform one
		t.Setenv(storeIDEnvironment, "store_environmentstore")
		t.Setenv(oidcTokenEnvironment, "oidc-token")
		transport := &mockTransport{t: t, handlers: []func(*http.Request) *http.Response{
			func(req *http.Request) *http.Response {
				require.Equal(t, "Bearer vercel_blob_rw_statictoken_secret", req.Header.Get("Authorization"))
				return mockResponse(http.StatusOK, `{"blobs":[]}`, nil)
			},
		}}
		client, err := NewFromToken(
			// #nosec G101 -- not a secret
			"vercel_blob_rw_statictoken_secret",
			&ClientOptions{
				HTTPClient: &http.Client{Transport: transport},
				APIURL:     "https://api.example.test/blob",
			},
		)
		require.NoError(t, err)
		require.Equal(t, "statictoken", client.StoreID())
		require.Nil(t, client.tokenSource, "the environment credential was not adopted")

		_, err = client.List(t.Context(), nil)
		require.NoError(t, err)
		transport.assertDone()
	})

	incompletePairs := []struct {
		name      string
		storeID   string
		oidcToken string
	}{
		{name: "no OIDC token", storeID: "store_tokenstore"},
		{name: "no store", oidcToken: "oidc-token"},
	}
	for _, test := range incompletePairs {
		t.Run(test.name, func(t *testing.T) {
			// Half a pair is not a credential, so the read-write token stays in use and the store comes from the token itself
			t.Setenv(storeIDEnvironment, test.storeID)
			t.Setenv(oidcTokenEnvironment, test.oidcToken)
			t.Setenv(oidcTokenFileEnvironment, "")
			// #nosec G101 -- not a secret
			t.Setenv(tokenEnvironment, "vercel_blob_rw_tokenstore_secret")
			transport := &mockTransport{t: t, handlers: []func(*http.Request) *http.Response{
				func(req *http.Request) *http.Response {
					require.Equal(t, "Bearer vercel_blob_rw_tokenstore_secret", req.Header.Get("Authorization"))
					require.Equal(t, "tokenstore", req.Header.Get("X-Vercel-Blob-Store-Id"))
					require.Regexp(t, `^tokenstore:\d+`, req.Header.Get("X-Api-Blob-Request-Id"))
					return mockResponse(http.StatusOK, `{"blobs":[]}`, nil)
				},
			}}
			client, err := NewFromEnv(&ClientOptions{
				HTTPClient: &http.Client{Transport: transport},
				APIURL:     "https://api.example.test/blob",
			})
			require.NoError(t, err)
			require.Equal(t, "tokenstore", client.StoreID())

			_, err = client.List(t.Context(), nil)
			require.NoError(t, err)
			transport.assertDone()
		})
	}

	t.Run("a token source never inherits the store of the environment token", func(t *testing.T) {
		// The environment token names its own store, which says nothing about the store the source is credentialed for, so a missing StoreID is reported instead
		withoutEnvironmentOIDCCredential(t)
		// #nosec G101 -- not a secret
		t.Setenv(tokenEnvironment, "vercel_blob_rw_tokenstore_secret")
		transport := &mockTransport{t: t}
		client, err := NewFromTokenSource(
			func(context.Context) (string, error) {
				return "source-token", nil
			},
			&NewFromTokenSourceOptions{
				ClientOptions: ClientOptions{
					HTTPClient: &http.Client{Transport: transport},
					APIURL:     "https://api.example.test/blob",
				},
			},
		)
		require.NoError(t, err)
		require.Empty(t, client.StoreID(), "an unconfigured store stays unset rather than guessed")

		_, err = client.List(t.Context(), nil)
		var validationErr *ValidationError
		require.ErrorAs(t, err, &validationErr)
		require.Equal(t, "NewFromTokenSourceOptions.StoreID", validationErr.Parameter)
		transport.assertDone()
	})

	t.Run("OIDC token removed after the client is created", func(t *testing.T) {
		// Name the credential that went missing instead of falling back to another store's token
		t.Setenv(storeIDEnvironment, "store_environmentstore")
		t.Setenv(oidcTokenEnvironment, "oidc-token")
		transport := &mockTransport{t: t}
		client, err := NewFromEnv(&ClientOptions{
			HTTPClient: &http.Client{Transport: transport},
			APIURL:     "https://api.example.test/blob",
		})
		require.NoError(t, err)

		t.Setenv(oidcTokenEnvironment, "")
		_, err = client.List(t.Context(), nil)
		require.ErrorContains(t, err, oidcTokenEnvironment+" is empty")
		transport.assertDone()
	})
}

func TestNewFromEnvReadsTheOIDCTokenFile(t *testing.T) {
	t.Run("the token file wins over a read-write token", func(t *testing.T) {
		// A platform that writes the credential to a file instead of the environment still gets the short-lived credential preferred
		token := newTestJWT(time.Now().Add(2*time.Hour), "one")
		t.Setenv(storeIDEnvironment, "store_environmentstore")
		t.Setenv(oidcTokenEnvironment, "")
		t.Setenv(oidcTokenFileEnvironment, writeOIDCTokenFile(t, token+"\n"))
		// #nosec G101 -- not a secret
		t.Setenv(tokenEnvironment, "vercel_blob_rw_environmentstore_secret")
		transport := &mockTransport{t: t, handlers: []func(*http.Request) *http.Response{
			func(req *http.Request) *http.Response {
				require.Equal(t, "Bearer "+token, req.Header.Get("Authorization"), "the trailing newline is not part of the token")
				require.Equal(t, "environmentstore", req.Header.Get("X-Vercel-Blob-Store-Id"))
				return mockResponse(http.StatusOK, `{"blobs":[]}`, nil)
			},
		}}

		client, err := NewFromEnv(&ClientOptions{
			HTTPClient: &http.Client{Transport: transport},
			APIURL:     "https://api.example.test/blob",
		})
		require.NoError(t, err)
		require.Equal(t, "environmentstore", client.StoreID())
		require.Equal(t, oidcTokenFileEnvironment, client.credential)
		require.Empty(t, client.staticToken, "an unrelated read-write token is not a second credential to sign with")

		_, err = client.List(t.Context(), nil)
		require.NoError(t, err)
		transport.assertDone()
	})

	t.Run("VERCEL_OIDC_TOKEN wins over the token file", func(t *testing.T) {
		t.Setenv(storeIDEnvironment, "store_environmentstore")
		t.Setenv(oidcTokenEnvironment, "oidc-environment")
		t.Setenv(oidcTokenFileEnvironment, writeOIDCTokenFile(t, "oidc-file"))
		transport := &mockTransport{t: t, handlers: []func(*http.Request) *http.Response{
			func(req *http.Request) *http.Response {
				require.Equal(t, "Bearer oidc-environment", req.Header.Get("Authorization"))
				return mockResponse(http.StatusOK, `{"blobs":[]}`, nil)
			},
		}}
		client, err := NewFromEnv(&ClientOptions{
			HTTPClient: &http.Client{Transport: transport},
			APIURL:     "https://api.example.test/blob",
		})
		require.NoError(t, err)
		require.Equal(t, oidcTokenEnvironment, client.credential)

		_, err = client.List(t.Context(), nil)
		require.NoError(t, err)
		transport.assertDone()
	})

	t.Run("a token file without a store falls back to the read-write token", func(t *testing.T) {
		// An OIDC token embeds no store, so without BLOB_STORE_ID the file is never read
		t.Setenv(storeIDEnvironment, "")
		t.Setenv(oidcTokenEnvironment, "")
		t.Setenv(oidcTokenFileEnvironment, filepath.Join(t.TempDir(), "missing"))
		// #nosec G101 -- not a secret
		t.Setenv(tokenEnvironment, "vercel_blob_rw_tokenstore_secret")

		client, err := NewFromEnv(nil)
		require.NoError(t, err)
		require.Equal(t, "tokenstore", client.StoreID())
		require.Equal(t, "vercel_blob_rw_tokenstore_secret", client.staticToken)
	})

	rejectedFiles := []struct {
		name      string
		path      func(t *testing.T) string
		errorText string
	}{
		{
			name: "a missing token file is rejected",
			path: func(t *testing.T) string {
				t.Helper()
				return filepath.Join(t.TempDir(), "missing")
			},
			errorText: "read " + oidcTokenFileEnvironment,
		},
		{
			name: "an empty token file is rejected",
			path: func(t *testing.T) string {
				t.Helper()
				return writeOIDCTokenFile(t, " \n")
			},
			errorText: oidcTokenFileEnvironment + " points at an empty file",
		},
	}
	for _, test := range rejectedFiles {
		t.Run(test.name, func(t *testing.T) {
			// The environment selected the file as the credential, so one that yields no token is a mistake rather than a reason to fall back
			t.Setenv(storeIDEnvironment, "store_environmentstore")
			t.Setenv(oidcTokenEnvironment, "")
			t.Setenv(oidcTokenFileEnvironment, test.path(t))
			// #nosec G101 -- not a secret
			t.Setenv(tokenEnvironment, "vercel_blob_rw_environmentstore_secret")

			client, err := NewFromEnv(nil)
			require.Nil(t, client)
			require.ErrorContains(t, err, test.errorText)
			var validationErr *ValidationError
			require.ErrorAs(t, err, &validationErr)
			require.Equal(t, oidcTokenFileEnvironment, validationErr.Parameter)
		})
	}

	t.Run("the token file removed after the client is created", func(t *testing.T) {
		// A token with no expiry is read for every request, so a file that disappears is reported on the next one
		path := writeOIDCTokenFile(t, "oidc-token")
		t.Setenv(storeIDEnvironment, "store_environmentstore")
		t.Setenv(oidcTokenEnvironment, "")
		t.Setenv(oidcTokenFileEnvironment, path)
		transport := &mockTransport{t: t}
		client, err := NewFromEnv(&ClientOptions{
			HTTPClient: &http.Client{Transport: transport},
			APIURL:     "https://api.example.test/blob",
		})
		require.NoError(t, err)

		err = os.Remove(path)
		require.NoError(t, err)
		_, err = client.List(t.Context(), nil)
		require.ErrorIs(t, err, fs.ErrNotExist)
		require.ErrorContains(t, err, oidcTokenFileEnvironment)
		transport.assertDone()
	})
}

func TestOIDCTokenFileCachesUntilNearExpiry(t *testing.T) {
	t.Run("a token is kept until 30 minutes before it expires", func(t *testing.T) {
		expiresAt := time.Now().Add(2 * time.Hour)
		first := newTestJWT(expiresAt, "first")
		second := newTestJWT(time.Now().Add(3*time.Hour), "second")
		path := writeOIDCTokenFile(t, first)
		source := &oidcTokenFile{path: path}

		token, err := source.token(t.Context())
		require.NoError(t, err)
		require.Equal(t, first, token)
		require.Equal(t, expiresAt.Add(-oidcTokenFileRefreshMargin).Unix(), source.refreshAt.Unix())

		// The file is not read again while the cached token has more than the margin left
		err = os.WriteFile(path, []byte(second), 0o600)
		require.NoError(t, err)
		token, err = source.token(t.Context())
		require.NoError(t, err)
		require.Equal(t, first, token)

		// Once the margin is reached, the file is read again and the replacement it holds is adopted
		source.refreshAt = time.Now().Add(-time.Second)
		token, err = source.token(t.Context())
		require.NoError(t, err)
		require.Equal(t, second, token)
	})

	rereadTokens := map[string]func(subject string) string{
		"a token within 30 minutes of its expiry is read for every request": func(subject string) string {
			return newTestJWT(time.Now().Add(10*time.Minute), subject)
		},
		"a token with no expiry is read for every request": func(subject string) string {
			return "opaque-" + subject
		},
	}
	for name, newToken := range rereadTokens {
		t.Run(name, func(t *testing.T) {
			path := writeOIDCTokenFile(t, newToken("first"))
			source := &oidcTokenFile{path: path}

			token, err := source.token(t.Context())
			require.NoError(t, err)
			require.Equal(t, newToken("first"), token)

			err = os.WriteFile(path, []byte(newToken("second")), 0o600)
			require.NoError(t, err)
			token, err = source.token(t.Context())
			require.NoError(t, err)
			require.Equal(t, newToken("second"), token)
		})
	}
}

func TestJWTExpiryReadsOnlyTheExpClaim(t *testing.T) {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
	encode := func(payload string) string {
		return header + "." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".signature"
	}

	expiresAt := time.Unix(1_900_000_000, 0)
	tests := map[string]struct {
		token    string
		expected time.Time
		ok       bool
	}{
		"exp claim":             {token: encode(`{"exp":1900000000}`), expected: expiresAt, ok: true},
		"padded payload":        {token: header + "." + base64.URLEncoding.EncodeToString([]byte(`{"exp":1900000000}`)) + ".signature", expected: expiresAt, ok: true},
		"no exp claim":          {token: encode(`{"sub":"subject"}`)},
		"non-numeric exp claim": {token: encode(`{"exp":"soon"}`)},
		"payload is not JSON":   {token: encode(`not-json`)},
		"payload is not base64": {token: header + ".!!!.signature"},
		"two segments":          {token: header + "." + base64.RawURLEncoding.EncodeToString([]byte(`{"exp":1900000000}`))},
		// #nosec G101 -- not a secret
		"opaque token": {token: "opaque-token"},
		"empty token":  {token: ""},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			actual, ok := jwtExpiry(test.token)
			require.Equal(t, test.ok, ok)
			require.True(t, test.expected.Equal(actual), "expected %v, got %v", test.expected, actual)
		})
	}
}

func TestTransportErrorsPreserveCancellationAndCause(t *testing.T) {
	transportErr := errors.New("transport failed")
	client, err := NewFromToken("token", &ClientOptions{
		HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, transportErr
		})},
		APIURL: "https://api.example.test/blob",
	})
	require.NoError(t, err)

	t.Run("ordinary failure", func(t *testing.T) {
		// Preserve an ordinary transport cause without cancellation classification
		_, err := client.Head(t.Context(), "blob.txt", nil)

		require.ErrorIs(t, err, transportErr)
		require.NotErrorIs(t, err, ErrRequestAborted)
	})

	t.Run("canceled request", func(t *testing.T) {
		// Classify context cancellation independently of the transport result
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := client.Head(ctx, "blob.txt", nil)

		require.ErrorIs(t, err, ErrRequestAborted)
		require.ErrorIs(t, err, context.Canceled)
	})
}

func TestControlPlaneResponseBodiesAreClosed(t *testing.T) {
	// Prepare bodies for every response path owned by Client.do
	successBody := &trackingReadCloser{reader: strings.NewReader(`{"pathname":"ok"}`)}
	errorBody := &trackingReadCloser{reader: strings.NewReader("unavailable")}
	malformedBody := &trackingReadCloser{reader: strings.NewReader("not-json")}
	noContentBody := &trackingReadCloser{reader: strings.NewReader("ignored")}
	client, transport := newMockClient(t,
		func(_ *http.Request) *http.Response { return responseWithBody(http.StatusOK, successBody) },
		func(_ *http.Request) *http.Response {
			return responseWithBody(http.StatusServiceUnavailable, errorBody)
		},
		func(_ *http.Request) *http.Response { return responseWithBody(http.StatusOK, malformedBody) },
		func(_ *http.Request) *http.Response { return responseWithBody(http.StatusNoContent, noContentBody) },
	)

	// Exercise success, service error, malformed JSON, and no-content responses
	_, err := client.Head(t.Context(), "success.txt", nil)
	require.NoError(t, err)
	_, err = client.Head(t.Context(), "service-error.txt", nil)
	require.ErrorIs(t, err, ErrServiceUnavailable)
	_, err = client.Head(t.Context(), "malformed.txt", nil)
	require.ErrorContains(t, err, "error parsing response body")
	_, err = client.Head(t.Context(), "no-content.txt", nil)
	require.NoError(t, err)

	// Every control-plane response is owned and closed by the client
	require.Equal(t, 1, successBody.closeCalls)
	require.Equal(t, 1, errorBody.closeCalls)
	require.Equal(t, 1, malformedBody.closeCalls)
	require.Equal(t, 1, noContentBody.closeCalls)
	transport.assertDone()
}

// withoutEnvironmentOIDCCredential keeps a test on the read-write token even when the process that runs it carries the platform credential
func withoutEnvironmentOIDCCredential(t *testing.T) {
	t.Helper()

	t.Setenv(storeIDEnvironment, "")
	t.Setenv(oidcTokenEnvironment, "")
	t.Setenv(oidcTokenFileEnvironment, "")
}

// writeOIDCTokenFile writes contents to a fresh file and returns its path
func writeOIDCTokenFile(t *testing.T, contents string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "oidc-token")
	err := os.WriteFile(path, []byte(contents), 0o600)
	require.NoError(t, err)

	return path
}

// newTestJWT builds an unsigned JWT whose exp claim is expiresAt, which is all the client reads from one
func newTestJWT(expiresAt time.Time, subject string) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"` + subject + `","exp":` + strconv.FormatInt(expiresAt.Unix(), 10) + `}`))

	return header + "." + payload + ".signature"
}

func newClientWithoutStaticToken(t *testing.T, expectedAuthorizations ...string) (*Client, *mockTransport) {
	t.Helper()

	withoutEnvironmentOIDCCredential(t)

	handlers := make([]func(*http.Request) *http.Response, 0, len(expectedAuthorizations))
	for _, expectedAuthorization := range expectedAuthorizations {
		//nolint:bodyclose // The client under test consumes and closes each returned response
		handlers = append(handlers, func(req *http.Request) *http.Response {
			require.Equal(t, expectedAuthorization, req.Header.Get("Authorization"))
			return mockResponse(http.StatusOK, `{"blobs":[]}`, nil)
		})
	}
	transport := &mockTransport{t: t, handlers: handlers}
	client, err := NewFromEnv(&ClientOptions{
		HTTPClient: &http.Client{Transport: transport},
		APIURL:     "https://api.example.test/blob",
	})
	require.NoError(t, err)

	return client, transport
}

func newClientWithTokenSource(t *testing.T, source TokenSource) (*Client, *mockTransport) {
	t.Helper()

	transport := &mockTransport{t: t}
	client, err := NewFromTokenSource(source, &NewFromTokenSourceOptions{
		ClientOptions: ClientOptions{
			HTTPClient: &http.Client{Transport: transport},
			APIURL:     "https://api.example.test/blob",
		},
		StoreID: "storeid",
	})
	require.NoError(t, err)

	return client, transport
}

func responseWithBody(statusCode int, body io.ReadCloser) *http.Response {
	return &http.Response{
		StatusCode: statusCode,
		Status:     http.StatusText(statusCode),
		Header:     http.Header{},
		Body:       body,
	}
}

func TestValidatePathnameRejectsDotSegmentsAndControlCharacters(t *testing.T) {
	// Dots inside a name, escaped dots and format characters all read back as written
	for _, pathname := range []string{"a/.hidden", "a/..b", "trailing.", "%2e%2e/x", "a\u200bb", "a\ufeffb", "folder/"} {
		require.NoError(t, validatePathname(pathname), pathname)
	}

	tests := []struct {
		pathname  string
		errorText string
	}{
		{pathname: "dot/../parent.txt", errorText: `"." or ".." segments`},
		{pathname: "dot/./current.txt", errorText: `"." or ".." segments`},
		{pathname: "..", errorText: `"." or ".." segments`},
		{pathname: "folder/../", errorText: `"." or ".." segments`},
		{pathname: "line\nbreak.txt", errorText: "control characters"},
		{pathname: "del\x7f.txt", errorText: "control characters"},
		{pathname: "nel\u0085.txt", errorText: "control characters"},
	}
	for _, test := range tests {
		err := validatePathname(test.pathname)
		require.ErrorContains(t, err, test.errorText, "%q", test.pathname)
		require.ErrorIs(t, err, ErrInvalidInput)
	}
}

func TestRawURLHasDotSegmentReadsURLsAsTheServiceDoes(t *testing.T) {
	const origin = "https://s.public.blob.vercel-storage.com"
	dotted := []string{
		origin + "/dot/../parent.txt",
		origin + "/a/./b",
		origin + "/a/%2E%2e/b",
		origin + "/a/.%2e/b",
		origin + `/a\..\b`,
		// A backslash right after the host still starts the path, and tabs and newlines are dropped
		origin + `\..\parent.txt`,
		origin + `\p\..\parent.txt`,
		origin + "/p/.\n./parent.txt",
		origin + "/p/%2\te/parent.txt",
		" " + origin + "/p/.. ",
	}
	for _, rawURL := range dotted {
		require.True(t, rawURLHasDotSegment(rawURL), "%q", rawURL)
	}

	undotted := []string{
		origin + "?x=/../y",
		origin + "#/../y",
		origin + "/a/..b/.hidden",
		origin + "/%252e%252e/x",
		origin + "/a?next=../b",
		origin,
	}
	for _, rawURL := range undotted {
		require.False(t, rawURLHasDotSegment(rawURL), "%q", rawURL)
	}
}

func TestReadWriteTokenStoreReadsOnlyCompleteTokens(t *testing.T) {
	tests := map[string]string{
		"vercel_blob_rw_storeid_secret":      "storeid",
		"vercel_blob_rw_storeid_se_cr_et":    "storeid",
		"vercel_blob_rw_storeid":             "",
		"vercel_blob_rw_storeid_":            "",
		"vercel_blob_rw__secret":             "",
		"vercel_blob_rw":                     "",
		"vercel_blob_client_storeid_payload": "",
		"eyJhbGciOiJSUzI1NiJ9.e30.signature": "",
		"":                                   "",
	}
	for token, expected := range tests {
		actual := readWriteTokenStore(token)
		require.Equal(t, expected, actual, "token %q", token)
	}

	allocations := testing.AllocsPerRun(1000, func() {
		storeIDSink = readWriteTokenStore("vercel_blob_rw_storeid_secret")
	})
	require.Zero(t, allocations)
}

func TestNewFromEnvTakesOneCredentialAndIgnoresTheEnvironmentToken(t *testing.T) {
	// A client signs client upload tokens with the credential it authenticates with, so a read-write token left in the environment is never adopted beside another
	t.Run("the platform credential wins", func(t *testing.T) {
		t.Setenv(storeIDEnvironment, "store_environmentstore")
		t.Setenv(oidcTokenEnvironment, "oidc-token")
		// #nosec G101 -- not a secret
		t.Setenv(tokenEnvironment, "vercel_blob_rw_tokenstore_secret")

		client, err := NewFromEnv(nil)
		require.NoError(t, err)
		require.Equal(t, "environmentstore", client.StoreID())
		require.Empty(t, client.staticToken, "an unrelated read-write token is not a second credential to sign with")
	})

	t.Run("a token source wins", func(t *testing.T) {
		withoutEnvironmentOIDCCredential(t)
		// #nosec G101 -- not a secret
		t.Setenv(tokenEnvironment, "vercel_blob_rw_tokenstore_secret")

		client, err := NewFromTokenSource(
			func(context.Context) (string, error) {
				return "source-token", nil
			},
			&NewFromTokenSourceOptions{StoreID: "store_sourcestore"},
		)
		require.NoError(t, err)
		require.Equal(t, "sourcestore", client.StoreID())
		require.Empty(t, client.staticToken)
	})

	t.Run("the request OIDC token wins", func(t *testing.T) {
		withoutEnvironmentOIDCCredential(t)
		// #nosec G101 -- not a secret
		t.Setenv(tokenEnvironment, "vercel_blob_rw_tokenstore_secret")

		client, err := NewFromRequest(newIncomingOIDCRequest(t, "oidc-header"), "oidcstore", nil)
		require.NoError(t, err)
		require.Equal(t, "oidcstore", client.StoreID())
		require.Equal(t, "oidc-header", client.staticToken)
	})
}

func TestNewFromEnvRejectsASigningTokenForAnotherStore(t *testing.T) {
	// The token authenticates every request against the store the header names, so one belonging elsewhere would sign client upload tokens for a store the caller never addressed
	t.Run("environment token against the environment store", func(t *testing.T) {
		withoutEnvironmentOIDCCredential(t)
		t.Setenv(storeIDEnvironment, "store_otherstore")
		// #nosec G101 -- not a secret
		t.Setenv(tokenEnvironment, "vercel_blob_rw_tokenstore_secret")

		client, err := NewFromEnv(nil)
		require.Nil(t, client)
		var validationErr *ValidationError
		require.ErrorAs(t, err, &validationErr)
		require.Equal(t, tokenEnvironment, validationErr.Parameter)
		require.ErrorContains(t, err, "addresses store tokenstore while "+storeIDEnvironment+" addresses store otherstore")
	})

	t.Run("agreeing credentials are accepted", func(t *testing.T) {
		withoutEnvironmentOIDCCredential(t)
		t.Setenv(storeIDEnvironment, "store_sharedstore")
		// #nosec G101 -- not a secret
		t.Setenv(tokenEnvironment, "vercel_blob_rw_sharedstore_secret")

		client, err := NewFromEnv(nil)
		require.NoError(t, err)
		require.Equal(t, "sharedstore", client.StoreID())
	})

	t.Run("a credential that names no store is nothing to reconcile", func(t *testing.T) {
		// A token outside the read-write format embeds no store, so there is no claim to contradict the configured one
		withoutEnvironmentOIDCCredential(t)
		t.Setenv(storeIDEnvironment, "store_configured")
		t.Setenv(tokenEnvironment, "opaque-token")

		_, err := NewFromEnv(nil)
		require.NoError(t, err)
	})
}

func TestErrorClassification(t *testing.T) {
	client, transport := newMockClient(t, func(_ *http.Request) *http.Response {
		headers := http.Header{"Retry-After": []string{"9"}}
		return mockResponse(http.StatusTooManyRequests, `{"error":{"code":"rate_limited","message":"slow down"}}`, headers)
	})

	_, err := client.Head(t.Context(), "images/a.png", nil)
	require.ErrorIs(t, err, ErrRateLimited)

	// The condition type, the base error and the sentinel all describe the same rejection
	var rateLimitedErr *RateLimitedError
	require.ErrorAs(t, err, &rateLimitedErr)
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	require.Equal(t, http.StatusTooManyRequests, apiErr.StatusCode)
	require.Equal(t, 9*time.Second, apiErr.RetryAfter)
	require.Equal(t, 9*time.Second, rateLimitedErr.RetryAfter)
	transport.assertDone()
}
