package oidc

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
)

const (
	tokenEnvironment     = "VERCEL_OIDC_TOKEN"      // #nosec G101 -- not a credential
	tokenFileEnvironment = "VERCEL_OIDC_TOKEN_FILE" // #nosec G101 -- not a credential
	tokenHeader          = "X-Vercel-Oidc-Token"    // #nosec G101 -- not a credential
)

// tokenHeaderSource names the header in an error, spelled the way the platform documents it
const tokenHeaderSource = "the x-vercel-oidc-token header" // #nosec G101 -- not a credential

// ErrNoToken reports that neither VERCEL_OIDC_TOKEN_FILE nor VERCEL_OIDC_TOKEN is set
var ErrNoToken = errors.New("no Vercel OIDC token: " + tokenFileEnvironment + " and " + tokenEnvironment + " are not set")

// GetTokenOptions configures GetTokenFromEnv and GetTokenFromRequest
type GetTokenOptions struct{}

// GetTokenFromEnv returns the Vercel OIDC token of the running workload
//
// It reads the file VERCEL_OIDC_TOKEN_FILE points at when that variable is set, and VERCEL_OIDC_TOKEN otherwise. The file is read on every call, because the platform replaces the token in place. When the variable is set and the file can't be read, GetTokenFromEnv returns the error instead of falling back to VERCEL_OIDC_TOKEN
//
// GetTokenFromEnv returns ErrNoToken when neither variable is set, and an error when the token has expired
func GetTokenFromEnv(_ context.Context, _ *GetTokenOptions) (string, error) {
	token, source, err := readToken()
	if err != nil {
		return "", err
	}

	err = checkToken(token, source)
	if err != nil {
		return "", err
	}

	return token, nil
}

// GetTokenFromRequest returns the Vercel OIDC token of the workload that handles r
//
// It returns the token in the x-vercel-oidc-token header of r when there is one, and calls GetTokenFromEnv with the context of r otherwise. A handler that calls it gets a token whether the token arrives with the request or in the environment
//
// The token in the header is checked the way GetTokenFromEnv checks one. When it is malformed or has expired, GetTokenFromRequest returns an error instead of falling back to GetTokenFromEnv
func GetTokenFromRequest(r *http.Request, options *GetTokenOptions) (string, error) {
	if r == nil {
		return "", errors.New("request is required")
	}

	// The header carries the token issued for this request, so it wins over the environment
	token := strings.TrimSpace(r.Header.Get(tokenHeader))
	if token != "" {
		err := checkToken(token, tokenHeaderSource)
		if err != nil {
			return "", err
		}

		return token, nil
	}

	token, err := GetTokenFromEnv(r.Context(), options)
	if errors.Is(err, ErrNoToken) {
		// ErrNoToken names only the variables, so the error adds the header that was read first
		return "", fmt.Errorf("%w, and the request has no x-vercel-oidc-token header", err)
	}

	return token, err
}

// checkToken returns an error when the token is malformed or has expired
// source names where the token came from, for the error
func checkToken(token, source string) error {
	expiresAt, err := expiry(token)
	if err != nil {
		return fmt.Errorf("the token in %s is malformed: %w", source, err)
	}

	if !expiresAt.IsZero() && !time.Now().Before(expiresAt) {
		return fmt.Errorf("the token in %s expired at %s", source, expiresAt.UTC().Format(time.RFC3339))
	}

	return nil
}

// readToken returns the token and the name of the variable it came from
func readToken() (string, string, error) {
	path := os.Getenv(tokenFileEnvironment)
	if path == "" {
		token := strings.TrimSpace(os.Getenv(tokenEnvironment))
		if token == "" {
			return "", "", ErrNoToken
		}

		return token, tokenEnvironment, nil
	}

	// #nosec G304 G703 -- the path comes from the environment, which is as trusted as the token it points at
	data, err := os.ReadFile(path)
	if err != nil {
		return "", "", fmt.Errorf("read %s: %w", tokenFileEnvironment, err)
	}

	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", "", errors.New(tokenFileEnvironment + " points at an empty file: " + path)
	}

	return token, tokenFileEnvironment, nil
}

// maxExpiry is the last second of the year 9999, the latest time that formats as RFC 3339
const maxExpiry = 253402300799

// expiry returns the time in the exp claim of a JWT, or the zero time when it has none
// An exp before 1970 is reported as 1970, and one after the year 9999 as the end of that year
//
// The signature is not verified: the token comes from the platform, and the services it is sent to verify it
func expiry(token string) (time.Time, error) {
	// A signed JWT has exactly three segments, and the payload is the second
	_, rest, ok := strings.Cut(token, ".")
	if !ok {
		return time.Time{}, errors.New("not a JWT")
	}

	encodedPayload, signature, ok := strings.Cut(rest, ".")
	if !ok || strings.Contains(signature, ".") {
		return time.Time{}, errors.New("not a JWT")
	}

	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(encodedPayload, "="))
	if err != nil {
		return time.Time{}, fmt.Errorf("decode payload: %w", err)
	}

	// A pointer tells a token with no exp claim from one whose exp is zero
	var claims struct {
		Exp *float64 `json:"exp"`
	}

	err = json.Unmarshal(payload, &claims)
	if err != nil {
		return time.Time{}, fmt.Errorf("decode payload: %w", err)
	}

	if claims.Exp == nil {
		return time.Time{}, nil
	}

	// The value is clamped before the conversion, because one that overflows has an implementation-specific result
	seconds := min(max(*claims.Exp, 0), maxExpiry)

	// The fraction of a second is dropped
	return time.Unix(int64(seconds), 0), nil
}
