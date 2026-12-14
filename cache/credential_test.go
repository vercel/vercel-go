package cache

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// workloadService answers the token exchanges and the Runtime Cache requests
// of a client that authenticates as the workload. A token exchange runs on a
// goroutine of its own, so the service records what it receives and leaves
// the assertions to the test.
type workloadService struct {
	// exchange answers the token exchange with this index, counting from 0.
	exchange func(index int, req *http.Request) (*http.Response, error)

	mu             sync.Mutex
	exchanges      []exchangeRequest
	authorizations []string
}

// exchangeRequest is what a token exchange request contained.
type exchangeRequest struct {
	method, url, token, audience string
}

func (s *workloadService) RoundTrip(req *http.Request) (*http.Response, error) {
	// Like http.Transport, the service doesn't answer a request that is over.
	err := req.Context().Err()
	if err != nil {
		return nil, fmt.Errorf("round trip: %w", err)
	}
	if req.URL.Host != "oidc.vercel.com" {
		s.mu.Lock()
		s.authorizations = append(s.authorizations, req.Header.Get("Authorization"))
		s.mu.Unlock()

		return mockResponse(http.StatusOK, "null", freshHeaders()), nil
	}

	var body struct {
		Token    string `json:"token"`
		Audience string `json:"aud"`
	}
	err = json.NewDecoder(req.Body).Decode(&body)
	if err != nil {
		return nil, fmt.Errorf("decoding the token exchange request: %w", err)
	}

	s.mu.Lock()
	index := len(s.exchanges)
	s.exchanges = append(s.exchanges, exchangeRequest{req.Method, req.URL.String(), body.Token, body.Audience})
	s.mu.Unlock()

	return s.exchange(index, req)
}

// received returns the token exchange requests and the Authorization header
// of each Runtime Cache request, both in the order they arrived.
func (s *workloadService) received() ([]exchangeRequest, []string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([]exchangeRequest(nil), s.exchanges...), append([]string(nil), s.authorizations...)
}

// exchangeOnce answers every token exchange with a token that lasts an hour.
func exchangeOnce(int, *http.Request) (*http.Response, error) {
	return exchangedToken("exchanged", time.Now().Add(time.Hour)), nil
}

// noExchange fails a token exchange that should not have been requested.
func noExchange(int, *http.Request) (*http.Response, error) {
	return nil, errors.New("unexpected token exchange")
}

// exchangedToken is the response to a token exchange.
func exchangedToken(token string, expiresAt time.Time) *http.Response {
	return mockResponse(http.StatusOK, fmt.Sprintf(`{"token":%q,"expiry":%d}`, token, expiresAt.Unix()), nil)
}

// workloadToken returns a token in the form of a Vercel OIDC token.
func workloadToken(expiresAt time.Time) string {
	payload := fmt.Sprintf(`{"exp":%d}`, expiresAt.Unix())

	return "header." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".signature"
}

// setWorkloadEnvironment configures New for a workload whose environment
// holds no request headers, only its Vercel OIDC token in variable.
func setWorkloadEnvironment(t *testing.T, variable, value string) {
	t.Helper()

	setTestEnvironment(t)
	t.Setenv("RUNTIME_CACHE_HEADERS", "")
	t.Setenv(variable, value)
}

// newWorkloadClient creates a client that authenticates as the workload and
// sends its requests to service.
func newWorkloadClient(t *testing.T, service *workloadService, options *ClientOptions) *Client {
	t.Helper()

	setWorkloadEnvironment(t, "VERCEL_OIDC_TOKEN", workloadToken(time.Now().Add(time.Hour)))
	var opts ClientOptions
	if options != nil {
		opts = *options
	}
	opts.HTTPClient = &http.Client{Transport: service}
	client, err := New(&opts)
	require.NoError(t, err)

	return client
}

func TestWorkloadIdentity(t *testing.T) {
	service := &workloadService{exchange: exchangeOnce}
	client := newWorkloadClient(t, service, nil)

	require.NoError(t, client.Set(t.Context(), "key", 42, nil))
	_, err := client.Get(t.Context(), "key", nil)
	require.NoError(t, err)
	require.NoError(t, client.Delete(t.Context(), "key", nil))
	require.NoError(t, client.ExpireTag(t.Context(), []string{"tag"}, nil))

	// One exchange serves every operation.
	exchanges, authorizations := service.received()
	require.Equal(t, []exchangeRequest{{
		method:   http.MethodPost,
		url:      "https://oidc.vercel.com/~token",
		token:    os.Getenv("VERCEL_OIDC_TOKEN"),
		audience: "https://runtime-cache.vercel.com",
	}}, exchanges)
	require.Equal(t, []string{"Bearer exchanged", "Bearer exchanged", "Bearer exchanged", "Bearer exchanged"}, authorizations)
}

func TestWorkloadIdentityRenewsTheToken(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service := &workloadService{exchange: func(index int, _ *http.Request) (*http.Response, error) {
			return exchangedToken(fmt.Sprintf("exchanged %d", index), time.Now().Add(time.Hour)), nil
		}}
		path := filepath.Join(t.TempDir(), "token")
		first := workloadToken(time.Now().Add(2 * time.Hour))
		require.NoError(t, os.WriteFile(path, []byte(first), 0o600))
		setWorkloadEnvironment(t, "VERCEL_OIDC_TOKEN_FILE", path)
		client, err := New(&ClientOptions{HTTPClient: &http.Client{Transport: service}})
		require.NoError(t, err)
		require.NoError(t, client.Delete(t.Context(), "key", nil))

		// The platform replaces the token of the workload in place.
		second := workloadToken(time.Now().Add(3 * time.Hour))
		require.NoError(t, os.WriteFile(path, []byte(second), 0o600))

		// The exchanged token is reused until a minute before it expires.
		time.Sleep(59*time.Minute - time.Millisecond)
		require.NoError(t, client.Delete(t.Context(), "key", nil))
		// Then the token the workload has at that time is exchanged.
		time.Sleep(time.Millisecond)
		require.NoError(t, client.Delete(t.Context(), "key", nil))

		exchanges, authorizations := service.received()
		require.Len(t, exchanges, 2)
		require.Equal(t, first, exchanges[0].token)
		require.Equal(t, second, exchanges[1].token)
		require.Equal(t, []string{"Bearer exchanged 0", "Bearer exchanged 0", "Bearer exchanged 1"}, authorizations)
	})
}

func TestWorkloadIdentitySharesOneExchange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		service := &workloadService{exchange: func(index int, req *http.Request) (*http.Response, error) {
			<-release

			return exchangeOnce(index, req)
		}}
		client := newWorkloadClient(t, service, nil)

		errs := make([]error, 10)
		var wg sync.WaitGroup
		for i := range errs {
			wg.Go(func() {
				errs[i] = client.Delete(t.Context(), "key", nil)
			})
		}

		// Every operation is now waiting for a token.
		synctest.Wait()
		exchanges, authorizations := service.received()
		require.Len(t, exchanges, 1)
		require.Empty(t, authorizations)

		close(release)
		wg.Wait()
		for _, err := range errs {
			require.NoError(t, err)
		}
		exchanges, authorizations = service.received()
		require.Len(t, exchanges, 1)
		require.Len(t, authorizations, len(errs))
	})
}

func TestWorkloadIdentityExchangeOutlivesItsOperation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		service := &workloadService{exchange: func(index int, req *http.Request) (*http.Response, error) {
			select {
			case <-release:
				return exchangeOnce(index, req)
			case <-req.Context().Done():
				return nil, fmt.Errorf("token exchange: %w", req.Context().Err())
			}
		}}
		client := newWorkloadClient(t, service, &ClientOptions{Timeout: 200 * time.Millisecond})

		// The timeout of an operation includes its wait for a token.
		start := time.Now()
		_, err := client.Get(t.Context(), "key", nil)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, `authentication for operation "get" failed`)
		require.Equal(t, 200*time.Millisecond, time.Since(start))
		_, authorizations := service.received()
		require.Empty(t, authorizations, "sent a request without a credential")

		// The exchange was not canceled with the operation that started it,
		// so its token serves the next operation.
		close(release)
		_, err = client.Get(t.Context(), "key", nil)
		require.NoError(t, err)
		exchanges, authorizations := service.received()
		require.Len(t, exchanges, 1)
		require.Equal(t, []string{"Bearer exchanged"}, authorizations)
	})
}

func TestWorkloadIdentityGivesUpOnAnExchange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service := &workloadService{exchange: func(index int, req *http.Request) (*http.Response, error) {
			if index > 0 {
				return exchangeOnce(index, req)
			}
			// The first exchange never gets an answer.
			<-req.Context().Done()

			return nil, fmt.Errorf("token exchange: %w", req.Context().Err())
		}}
		client := newWorkloadClient(t, service, nil)

		start := time.Now()
		require.ErrorIs(t, client.Delete(t.Context(), "key", nil), context.DeadlineExceeded)
		// Until the exchange is given up on, operations wait for it.
		time.Sleep(time.Until(start.Add(exchangeTimeout - time.Millisecond)))
		err := client.Delete(t.Context(), "key", nil)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, "exchange token")
		require.Equal(t, exchangeTimeout, time.Since(start))

		// The next operation starts another one.
		require.NoError(t, client.Delete(t.Context(), "key", nil))
		exchanges, authorizations := service.received()
		require.Len(t, exchanges, 2)
		require.Equal(t, []string{"Bearer exchanged"}, authorizations)
	})
}

func TestWorkloadIdentityExchangeFailure(t *testing.T) {
	service := &workloadService{exchange: func(index int, req *http.Request) (*http.Response, error) {
		if index > 0 {
			return exchangeOnce(index, req)
		}

		return mockResponse(http.StatusForbidden, `{"error":"the audience is not allowed"}`, nil), nil
	}}
	client := newWorkloadClient(t, service, nil)

	_, err := client.Get(t.Context(), "key", nil)
	require.ErrorContains(t, err, `authentication for operation "get" failed`)
	require.ErrorContains(t, err, "unexpected HTTP status 403: the audience is not allowed")
	require.NotErrorIs(t, err, ErrNotFound)
	// The status is not one of Runtime Cache.
	var apiErr *APIError
	require.NotErrorAs(t, err, &apiErr)
	_, authorizations := service.received()
	require.Empty(t, authorizations, "sent a request without a credential")

	// A failure is not remembered: the next operation exchanges again.
	_, err = client.Get(t.Context(), "key", nil)
	require.NoError(t, err)
	exchanges, authorizations := service.received()
	require.Len(t, exchanges, 2)
	require.Equal(t, []string{"Bearer exchanged"}, authorizations)
}

func TestWorkloadIdentityCanceledOperation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service := &workloadService{exchange: exchangeOnce}
		client := newWorkloadClient(t, service, nil)

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		err := client.Delete(ctx, "key", nil)
		require.ErrorIs(t, err, context.Canceled)
		require.ErrorContains(t, err, `authentication for operation "delete" failed`)

		// An exchange would run on another goroutine, so wait for any to end.
		synctest.Wait()
		exchanges, authorizations := service.received()
		require.Empty(t, exchanges, "exchanged a token for an operation that was already canceled")
		require.Empty(t, authorizations)

		// With a token to reuse, the operation gets as far as its request, as
		// it does when the environment configures the headers.
		require.NoError(t, client.Delete(t.Context(), "key", nil))
		err = client.Delete(ctx, "key", nil)
		require.ErrorIs(t, err, context.Canceled)
		require.ErrorContains(t, err, `request for operation "delete" failed`)
		exchanges, authorizations = service.received()
		require.Len(t, exchanges, 1)
		require.Equal(t, []string{"Bearer exchanged"}, authorizations)
	})
}

func TestWorkloadIdentityReportsAnUnusableToken(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	for name, tc := range map[string]struct{ variable, value, want string }{
		"missing file": {"VERCEL_OIDC_TOKEN_FILE", missing, "read VERCEL_OIDC_TOKEN_FILE"},
		"expired":      {"VERCEL_OIDC_TOKEN", workloadToken(time.Now().Add(-time.Minute)), "the token in VERCEL_OIDC_TOKEN expired at"},
		"malformed":    {"VERCEL_OIDC_TOKEN", "token", "the token in VERCEL_OIDC_TOKEN is malformed"},
	} {
		t.Run(name, func(t *testing.T) {
			service := &workloadService{exchange: noExchange}
			setWorkloadEnvironment(t, tc.variable, tc.value)
			// Only the absence of a token makes Runtime Cache unavailable.
			client, err := New(&ClientOptions{HTTPClient: &http.Client{Transport: service}})
			require.NoError(t, err)

			err = client.Delete(t.Context(), "key", nil)
			require.ErrorContains(t, err, `authentication for operation "delete" failed`)
			require.ErrorContains(t, err, tc.want)
			exchanges, authorizations := service.received()
			require.Empty(t, exchanges)
			require.Empty(t, authorizations, "sent a request without a credential")
		})
	}
}

func TestWorkloadIdentityReadsATokenFileWrittenLater(t *testing.T) {
	service := &workloadService{exchange: exchangeOnce}
	path := filepath.Join(t.TempDir(), "token")
	setWorkloadEnvironment(t, "VERCEL_OIDC_TOKEN_FILE", path)
	client, err := New(&ClientOptions{HTTPClient: &http.Client{Transport: service}})
	require.NoError(t, err)
	require.ErrorIs(t, client.Delete(t.Context(), "key", nil), fs.ErrNotExist)

	token := workloadToken(time.Now().Add(time.Hour))
	require.NoError(t, os.WriteFile(path, []byte(token), 0o600))
	require.NoError(t, client.Delete(t.Context(), "key", nil))
	exchanges, authorizations := service.received()
	require.Len(t, exchanges, 1)
	require.Equal(t, token, exchanges[0].token)
	require.Equal(t, []string{"Bearer exchanged"}, authorizations)
}

func TestWorkloadIdentityRequiresAToken(t *testing.T) {
	setWorkloadEnvironment(t, "VERCEL_OIDC_TOKEN", "")
	_, err := New(nil)
	var validation *ValidationError
	require.ErrorAs(t, err, &validation)
	require.Equal(t, "RUNTIME_CACHE_HEADERS", validation.Parameter)
	require.EqualError(t, err, "RUNTIME_CACHE_HEADERS is not set, and no Vercel OIDC token is available to authenticate with instead")
}

// Configured headers say how requests are authenticated, even when they hold
// no credential: the platform may add one to the requests on their way out.
func TestConfiguredHeadersPrecedeWorkloadIdentity(t *testing.T) {
	for name, tc := range map[string]struct{ headers, want string }{
		"without a credential": {`{}`, ""},
		"with a credential":    {`{"Authorization":"Bearer configured"}`, "Bearer configured"},
	} {
		t.Run(name, func(t *testing.T) {
			service := &workloadService{exchange: noExchange}
			setTestEnvironment(t)
			t.Setenv("RUNTIME_CACHE_HEADERS", tc.headers)
			t.Setenv("VERCEL_OIDC_TOKEN", workloadToken(time.Now().Add(time.Hour)))
			client, err := New(&ClientOptions{HTTPClient: &http.Client{Transport: service}})
			require.NoError(t, err)

			require.NoError(t, client.Delete(t.Context(), "key", nil))
			exchanges, authorizations := service.received()
			require.Empty(t, exchanges)
			require.Equal(t, []string{tc.want}, authorizations)
		})
	}
}

func TestReuseUntil(t *testing.T) {
	now := time.Date(2026, time.December, 14, 12, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		expiresAt time.Time
		// reused is how long the token is reused for, from now.
		reused time.Duration
	}{
		"until a minute before the expiry":      {now.Add(time.Hour), 59 * time.Minute},
		"for half of a lifetime of two minutes": {now.Add(2 * time.Minute), time.Minute},
		"for half of a shorter lifetime":        {now.Add(10 * time.Second), 5 * time.Second},
		"not at the expiry":                     {now, 0},
		"not after the expiry":                  {now.Add(-time.Hour), 0},
		"not with an unknown expiry":            {time.Time{}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			until := reuseUntil(now, tc.expiresAt)
			if tc.reused == 0 {
				require.False(t, now.Before(until), "reused until %s", until)

				return
			}
			require.Equal(t, now.Add(tc.reused), until)
		})
	}
}
