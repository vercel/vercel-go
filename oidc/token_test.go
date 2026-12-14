package oidc_test

import (
	"context"
	"encoding/base64"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vercel/vercel-go/oidc"
)

func jwt(expiresAt time.Time) string {
	return jwtWithPayload(fmt.Sprintf(`{"exp":%d}`, expiresAt.Unix()))
}

func jwtWithPayload(payload string) string {
	return "header." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".signature"
}

func writeTokenFile(t *testing.T, content string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	return path
}

func TestGetTokenReadsTheFileOnEveryCall(t *testing.T) {
	first := jwt(time.Now().Add(time.Hour))
	path := writeTokenFile(t, first+"\n")
	t.Setenv("VERCEL_OIDC_TOKEN_FILE", path)
	t.Setenv("VERCEL_OIDC_TOKEN", "stale")

	got, err := oidc.GetToken(context.Background(), nil)
	require.NoError(t, err)
	assert.Equal(t, first, got)

	// The platform replaces the token in place
	second := jwt(time.Now().Add(2 * time.Hour))
	require.NoError(t, os.WriteFile(path, []byte(second), 0o600))

	got, err = oidc.GetToken(context.Background(), &oidc.GetTokenOptions{})
	require.NoError(t, err)
	assert.Equal(t, second, got)
}

func TestGetTokenFallsBackToTheEnvironmentToken(t *testing.T) {
	want := jwt(time.Now().Add(time.Hour))
	t.Setenv("VERCEL_OIDC_TOKEN_FILE", "")
	t.Setenv("VERCEL_OIDC_TOKEN", want)

	got, err := oidc.GetToken(context.Background(), nil)
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestGetTokenWithoutAToken(t *testing.T) {
	t.Setenv("VERCEL_OIDC_TOKEN_FILE", "")
	t.Setenv("VERCEL_OIDC_TOKEN", "")

	_, err := oidc.GetToken(context.Background(), nil)
	require.ErrorIs(t, err, oidc.ErrNoToken)
}

// A missing token file is an error, and the environment token must not stand in for it
func TestGetTokenDoesNotFallBackWhenTheFileIsMissing(t *testing.T) {
	t.Setenv("VERCEL_OIDC_TOKEN_FILE", filepath.Join(t.TempDir(), "missing"))
	t.Setenv("VERCEL_OIDC_TOKEN", jwt(time.Now().Add(time.Hour)))

	_, err := oidc.GetToken(context.Background(), nil)
	require.ErrorIs(t, err, fs.ErrNotExist)
}

func TestGetTokenAcceptsAnyNumericExpiry(t *testing.T) {
	inAnHour := time.Now().Add(time.Hour).Unix()

	tests := map[string]string{
		"no exp":               `{}`,
		"fraction of a second": fmt.Sprintf(`{"exp":%d.5}`, inAnHour),
		"exponent":             fmt.Sprintf(`{"exp":%d0e-1}`, inAnHour),
		"after the year 9999":  `{"exp":1e19}`,
	}

	for name, payload := range tests {
		t.Run(name, func(t *testing.T) {
			want := jwtWithPayload(payload)
			t.Setenv("VERCEL_OIDC_TOKEN_FILE", writeTokenFile(t, want))

			got, err := oidc.GetToken(context.Background(), nil)
			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}
}

func TestGetTokenRejectsUnusableTokens(t *testing.T) {
	tests := map[string]struct {
		content string
		want    string
	}{
		"empty file":       {content: "\n", want: "empty file"},
		"expired":          {content: jwt(time.Now().Add(-time.Minute)), want: "expired at"},
		"not a JWT":        {content: "token", want: "malformed"},
		"four segments":    {content: jwt(time.Now().Add(time.Hour)) + ".extra", want: "malformed"},
		"exp is zero":      {content: jwtWithPayload(`{"exp":0}`), want: "expired at 1970-01-01T00:00:00Z"},
		"exp before 1970":  {content: jwtWithPayload(`{"exp":-1e19}`), want: "expired at 1970-01-01T00:00:00Z"},
		"exp not a number": {content: jwtWithPayload(`{"exp":"soon"}`), want: "malformed"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("VERCEL_OIDC_TOKEN_FILE", writeTokenFile(t, test.content))

			_, err := oidc.GetToken(context.Background(), nil)
			require.ErrorContains(t, err, test.want)
		})
	}
}
