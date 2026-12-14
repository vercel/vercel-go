package oidc_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vercel/vercel-go/oidc"
)

const exchangeAudience = "https://api.example.com"

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// exchangeOptions returns options whose HTTP client answers every request with respond
func exchangeOptions(respond roundTripFunc) *oidc.ExchangeTokenOptions {
	return &oidc.ExchangeTokenOptions{HTTPClient: &http.Client{Transport: respond}}
}

// respondWith returns options whose HTTP client answers every request with the same response
func respondWith(statusCode int, body string) *oidc.ExchangeTokenOptions {
	return exchangeOptions(func(*http.Request) (*http.Response, error) {
		return exchangeResponse(statusCode, body), nil
	})
}

func exchangeResponse(statusCode int, body string) *http.Response {
	return &http.Response{
		StatusCode: statusCode,
		Status:     http.StatusText(statusCode),
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestExchangeTokenSendsTheTokenAndTheAudience(t *testing.T) {
	original := jwt(time.Now().Add(time.Hour))
	expiresAt := time.Now().Add(30 * time.Minute).Truncate(time.Second)

	var (
		request *http.Request
		body    []byte
	)

	options := exchangeOptions(func(r *http.Request) (*http.Response, error) {
		request = r

		var err error

		body, err = io.ReadAll(r.Body)
		if err != nil {
			return nil, fmt.Errorf("read the request body: %w", err)
		}

		return exchangeResponse(http.StatusOK, fmt.Sprintf(`{"token":"exchanged","expiry":%d}`, expiresAt.Unix())), nil
	})

	result, err := oidc.ExchangeToken(context.Background(), original, exchangeAudience, options)
	require.NoError(t, err)
	assert.Equal(t, "exchanged", result.Token)
	assert.True(t, expiresAt.Equal(result.ExpiresAt), "expires at %s, want %s", result.ExpiresAt, expiresAt)

	require.NotNil(t, request)
	assert.Equal(t, http.MethodPost, request.Method)
	assert.Equal(t, "https://oidc.vercel.com/~token", request.URL.String())
	assert.Equal(t, "application/json", request.Header.Get("Content-Type"))
	assert.Equal(t, "application/json", request.Header.Get("Accept"))
	assert.JSONEq(t, fmt.Sprintf(`{"token":%q,"aud":%q}`, original, exchangeAudience), string(body))
}

func TestExchangeTokenFindsTheExpiry(t *testing.T) {
	reported := time.Now().Add(time.Hour).Truncate(time.Second)
	claimed := reported.Add(time.Hour)

	tests := map[string]struct {
		body string
		want time.Time
	}{
		"reported by the endpoint":              {body: fmt.Sprintf(`{"token":%q,"expiry":%d}`, jwt(claimed), reported.Unix()), want: reported},
		"reported for a token that is not JWT":  {body: fmt.Sprintf(`{"token":"opaque","expiry":%d}`, reported.Unix()), want: reported},
		"in the token when none is reported":    {body: fmt.Sprintf(`{"token":%q}`, jwt(claimed)), want: claimed},
		"in the token when null is reported":    {body: fmt.Sprintf(`{"token":%q,"expiry":null}`, jwt(claimed)), want: claimed},
		"in the token when text is reported":    {body: fmt.Sprintf(`{"token":%q,"expiry":"soon"}`, jwt(claimed)), want: claimed},
		"unknown for a token that is not a JWT": {body: `{"token":"opaque"}`, want: time.Time{}},
		"unknown for a token with no exp":       {body: fmt.Sprintf(`{"token":%q}`, jwtWithPayload(`{}`)), want: time.Time{}},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			result, err := oidc.ExchangeToken(context.Background(), "original", exchangeAudience, respondWith(http.StatusOK, test.body))
			require.NoError(t, err)
			assert.True(t, test.want.Equal(result.ExpiresAt), "expires at %s, want %s", result.ExpiresAt, test.want)
		})
	}
}

func TestExchangeTokenReportsARefusal(t *testing.T) {
	tests := map[string]struct {
		statusCode int
		body       string
		want       string
	}{
		"with a reason":          {statusCode: http.StatusBadRequest, body: `{"error":"the audience is reserved"}`, want: "exchange token: unexpected HTTP status 400: the audience is reserved"},
		"with an empty reason":   {statusCode: http.StatusUnauthorized, body: `{"error":""}`, want: "exchange token: unexpected HTTP status 401"},
		"with a reason object":   {statusCode: http.StatusForbidden, body: `{"error":{"code":"forbidden"}}`, want: "exchange token: unexpected HTTP status 403"},
		"with a body of no JSON": {statusCode: http.StatusBadGateway, body: `<html>Bad Gateway</html>`, want: "exchange token: unexpected HTTP status 502"},
		"with no body":           {statusCode: http.StatusServiceUnavailable, body: ``, want: "exchange token: unexpected HTTP status 503"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := oidc.ExchangeToken(context.Background(), "original", exchangeAudience, respondWith(test.statusCode, test.body))
			require.EqualError(t, err, test.want)
		})
	}
}

func TestExchangeTokenRejectsAResponseWithoutAToken(t *testing.T) {
	tests := map[string]struct {
		body string
		want string
	}{
		"not JSON":       {body: `exchanged`, want: "decode response"},
		"no body":        {body: ``, want: "decode response"},
		"not an object":  {body: `"exchanged"`, want: "decode response"},
		"token missing":  {body: `{"expiry":1}`, want: "the response has no token"},
		"token is empty": {body: `{"token":""}`, want: "the response has no token"},
		"token is null":  {body: `{"token":null}`, want: "the response has no token"},
		"token not text": {body: `{"token":1}`, want: "decode response"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := oidc.ExchangeToken(context.Background(), "original", exchangeAudience, respondWith(http.StatusOK, test.body))
			require.ErrorContains(t, err, test.want)
		})
	}
}

func TestExchangeTokenRequiresATokenAndAnAudience(t *testing.T) {
	options := exchangeOptions(func(r *http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("unexpected request to %s", r.URL)
	})

	_, err := oidc.ExchangeToken(context.Background(), "", exchangeAudience, options)
	require.EqualError(t, err, "exchange token: the token is empty")

	_, err = oidc.ExchangeToken(context.Background(), "original", "", options)
	require.EqualError(t, err, "exchange token: the audience is empty")
}

// A redirect would send the token in the request body to another URL
func TestExchangeTokenDoesNotFollowRedirects(t *testing.T) {
	requests := 0
	options := exchangeOptions(func(*http.Request) (*http.Response, error) {
		requests++

		res := exchangeResponse(http.StatusTemporaryRedirect, "")
		res.Header.Set("Location", "https://elsewhere.example/~token")

		return res, nil
	})

	_, err := oidc.ExchangeToken(context.Background(), "original", exchangeAudience, options)
	require.EqualError(t, err, "exchange token: unexpected HTTP status 307")
	assert.Equal(t, 1, requests)
	assert.Nil(t, options.HTTPClient.CheckRedirect, "changed the caller's HTTP client")
}

func TestExchangeTokenUsesTheDefaultHTTPClient(t *testing.T) {
	original := *http.DefaultClient

	t.Cleanup(func() { *http.DefaultClient = original })

	used := false
	http.DefaultClient.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		used = true

		return exchangeResponse(http.StatusOK, `{"token":"exchanged"}`), nil
	})

	for name, options := range map[string]*oidc.ExchangeTokenOptions{"no options": nil, "empty options": {}} {
		t.Run(name, func(t *testing.T) {
			used = false

			result, err := oidc.ExchangeToken(context.Background(), "original", exchangeAudience, options)
			require.NoError(t, err)
			assert.Equal(t, "exchanged", result.Token)
			assert.True(t, used, "did not use http.DefaultClient")
			assert.Nil(t, http.DefaultClient.CheckRedirect, "changed http.DefaultClient")
		})
	}
}

func TestExchangeTokenStopsWithItsContext(t *testing.T) {
	original := jwt(time.Now().Add(time.Hour))
	options := exchangeOptions(func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()

		return nil, r.Context().Err()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	_, err := oidc.ExchangeToken(ctx, original, exchangeAudience, options)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.NotContains(t, err.Error(), original, "the error contains the token")
}
