package oidc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

const (
	// exchangeURL is the endpoint that issues a token with another audience in return for a Vercel OIDC token
	exchangeURL = "https://oidc.vercel.com/~token"
	// maxExchangeResponseSize is how much of a response ExchangeToken reads, which is far more than a token takes
	maxExchangeResponseSize = 64 << 10
)

// ExchangeTokenOptions configures ExchangeToken
type ExchangeTokenOptions struct {
	// HTTPClient sends the request, and http.DefaultClient does when it is nil
	//
	// Redirects are not followed, so the token is sent to the exchange endpoint and nowhere else
	HTTPClient *http.Client
}

// ExchangeTokenResult is the token ExchangeToken obtained
type ExchangeTokenResult struct {
	// Token is the new token, whose aud claim is the requested audience
	Token string
	// ExpiresAt is the time Token expires, or the zero time when that is unknown
	ExpiresAt time.Time
}

// ExchangeToken exchanges a Vercel OIDC token for one with another audience, matching exchangeVercelOidcToken in the JavaScript @vercel/oidc package
//
// The token GetToken returns has the audience https://vercel.com/<team>. A service that only accepts tokens issued for itself expects its own audience instead, and ExchangeToken gets a token with it. The new token identifies the same workload, and its issuer is https://oidc.vercel.com/<team> whatever the issuer of the original
//
// Every call sends a request, so keep the result and use it until ExpiresAt. After that, exchange the token GetToken returns at that time
//
// ExchangeToken returns an error when the token or the audience is empty, and when the endpoint refuses the exchange, with the reason the endpoint gave
func ExchangeToken(ctx context.Context, token string, audience string, options *ExchangeTokenOptions) (ExchangeTokenResult, error) {
	if token == "" {
		return ExchangeTokenResult{}, errors.New("exchange token: the token is empty")
	}

	if audience == "" {
		return ExchangeTokenResult{}, errors.New("exchange token: the audience is empty")
	}

	body, err := json.Marshal(exchangeRequest{Token: token, Audience: audience})
	if err != nil {
		return ExchangeTokenResult{}, fmt.Errorf("exchange token: encode request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, exchangeURL, bytes.NewReader(body))
	if err != nil {
		return ExchangeTokenResult{}, fmt.Errorf("exchange token: create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	res, err := exchangeClient(options).Do(req)
	if err != nil {
		return ExchangeTokenResult{}, fmt.Errorf("exchange token: %w", err)
	}
	//nolint:errcheck // The response has been consumed before this returns
	defer res.Body.Close()

	data, err := io.ReadAll(io.LimitReader(res.Body, maxExchangeResponseSize))
	if err != nil {
		return ExchangeTokenResult{}, fmt.Errorf("exchange token: read response: %w", err)
	}

	if res.StatusCode < http.StatusOK || res.StatusCode >= http.StatusMultipleChoices {
		return ExchangeTokenResult{}, exchangeRefusal(res.StatusCode, data)
	}

	var response exchangeResponse

	err = json.Unmarshal(data, &response)
	if err != nil {
		return ExchangeTokenResult{}, fmt.Errorf("exchange token: decode response: %w", err)
	}

	if response.Token == "" {
		return ExchangeTokenResult{}, errors.New("exchange token: the response has no token")
	}

	return ExchangeTokenResult{Token: response.Token, ExpiresAt: response.expiresAt()}, nil
}

// exchangeRequest is the body of a request to the exchange endpoint
type exchangeRequest struct {
	Token    string `json:"token"`
	Audience string `json:"aud"`
}

// exchangeResponse is the body of a response that carries a new token
type exchangeResponse struct {
	Token string `json:"token"`
	// Expiry is the exp claim of Token, in seconds since 1970
	// It is decoded as any value, so that a response without a usable one still yields its token
	Expiry any `json:"expiry"`
}

// expiresAt returns the expiry the endpoint reported, or else the one in the token itself, or else the zero time
func (r exchangeResponse) expiresAt() time.Time {
	seconds, ok := r.Expiry.(float64)
	if ok {
		return unixTime(seconds)
	}

	expiresAt, err := expiry(r.Token)
	if err != nil {
		return time.Time{}
	}

	return expiresAt
}

// exchangeRefusal describes a response that carries no token
//
// The body of such a response is a JSON object whose error field holds the reason, and any other body is left out
func exchangeRefusal(statusCode int, body []byte) error {
	var refusal struct {
		Error string `json:"error"`
	}

	err := json.Unmarshal(body, &refusal)
	if err != nil || refusal.Error == "" {
		return fmt.Errorf("exchange token: unexpected HTTP status %d", statusCode)
	}

	return fmt.Errorf("exchange token: unexpected HTTP status %d: %s", statusCode, refusal.Error)
}

// exchangeClient returns a copy of the configured client that doesn't follow redirects, which would send the token in the request body to another URL
func exchangeClient(options *ExchangeTokenOptions) *http.Client {
	base := http.DefaultClient
	if options != nil && options.HTTPClient != nil {
		base = options.HTTPClient
	}

	client := *base
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	return &client
}
