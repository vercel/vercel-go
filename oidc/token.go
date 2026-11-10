package oidc

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

const (
	tokenEnvironment     = "VERCEL_OIDC_TOKEN"      // #nosec G101 -- not a credential
	tokenFileEnvironment = "VERCEL_OIDC_TOKEN_FILE" // #nosec G101 -- not a credential
)

// ErrNoToken reports that neither VERCEL_OIDC_TOKEN_FILE nor VERCEL_OIDC_TOKEN is set
var ErrNoToken = errors.New("oidc: no Vercel OIDC token: " + tokenFileEnvironment + " and " + tokenEnvironment + " are not set")

// GetTokenOptions configures GetToken
type GetTokenOptions struct{}

// GetToken returns the Vercel OIDC token of the running workload
//
// It reads the file VERCEL_OIDC_TOKEN_FILE names when that variable is set, and VERCEL_OIDC_TOKEN otherwise. The file is read on every call, because the platform replaces the token in place. When the variable is set and the file can't be read, GetToken returns the error instead of falling back to VERCEL_OIDC_TOKEN
//
// GetToken returns ErrNoToken when neither variable is set, and an error when the token has expired
func GetToken(_ context.Context, _ *GetTokenOptions) (string, error) {
	token, source, err := readToken()
	if err != nil {
		return "", err
	}

	expiresAt, err := expiry(token)
	if err != nil {
		return "", fmt.Errorf("oidc: the token in %s is malformed: %w", source, err)
	}

	if !expiresAt.IsZero() && !time.Now().Before(expiresAt) {
		return "", fmt.Errorf("oidc: the token in %s expired at %s", source, expiresAt.UTC().Format(time.RFC3339))
	}

	return token, nil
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
		return "", "", fmt.Errorf("oidc: read %s: %w", tokenFileEnvironment, err)
	}

	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", "", errors.New("oidc: " + tokenFileEnvironment + " names an empty file: " + path)
	}

	return token, tokenFileEnvironment, nil
}

// expiry returns the time in the exp claim of a JWT, or the zero time when it has none
//
// The signature is not verified: the token comes from the platform, and the services it is sent to verify it
func expiry(token string) (time.Time, error) {
	segments := strings.Split(token, ".")
	if len(segments) != 3 {
		return time.Time{}, errors.New("not a JWT")
	}

	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(segments[1], "="))
	if err != nil {
		return time.Time{}, fmt.Errorf("decode payload: %w", err)
	}

	var claims struct {
		Exp float64 `json:"exp"`
	}

	err = json.Unmarshal(payload, &claims)
	if err != nil {
		return time.Time{}, fmt.Errorf("decode payload: %w", err)
	}

	if claims.Exp == 0 {
		return time.Time{}, nil
	}

	return time.Unix(int64(claims.Exp), 0), nil
}
