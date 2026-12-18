package oidc_test

import (
	"context"
	"encoding/base64"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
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

func requestWithToken(token string) *http.Request {
	r := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", nil)
	if token != "" {
		r.Header.Set("X-Vercel-Oidc-Token", token)
	}

	return r
}

func TestGetTokenFromEnvReadsTheFileOnEveryCall(t *testing.T) {
	first := jwt(time.Now().Add(time.Hour))
	path := writeTokenFile(t, first+"\n")
	t.Setenv("VERCEL_OIDC_TOKEN_FILE", path)
	t.Setenv("VERCEL_OIDC_TOKEN", "stale")

	got, err := oidc.GetTokenFromEnv(context.Background(), nil)
	require.NoError(t, err)
	assert.Equal(t, first, got)

	// The platform replaces the token in place
	second := jwt(time.Now().Add(2 * time.Hour))
	require.NoError(t, os.WriteFile(path, []byte(second), 0o600))

	got, err = oidc.GetTokenFromEnv(context.Background(), &oidc.GetTokenOptions{})
	require.NoError(t, err)
	assert.Equal(t, second, got)
}

func TestGetTokenFromEnvFallsBackToTheEnvironmentToken(t *testing.T) {
	want := jwt(time.Now().Add(time.Hour))
	t.Setenv("VERCEL_OIDC_TOKEN_FILE", "")
	t.Setenv("VERCEL_OIDC_TOKEN", want)

	got, err := oidc.GetTokenFromEnv(context.Background(), nil)
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestGetTokenFromEnvWithoutAToken(t *testing.T) {
	t.Setenv("VERCEL_OIDC_TOKEN_FILE", "")
	t.Setenv("VERCEL_OIDC_TOKEN", "")

	_, err := oidc.GetTokenFromEnv(context.Background(), nil)
	require.ErrorIs(t, err, oidc.ErrNoToken)
}

// A missing token file is an error, and the environment token must not stand in for it
func TestGetTokenFromEnvDoesNotFallBackWhenTheFileIsMissing(t *testing.T) {
	t.Setenv("VERCEL_OIDC_TOKEN_FILE", filepath.Join(t.TempDir(), "missing"))
	t.Setenv("VERCEL_OIDC_TOKEN", jwt(time.Now().Add(time.Hour)))

	_, err := oidc.GetTokenFromEnv(context.Background(), nil)
	require.ErrorIs(t, err, fs.ErrNotExist)
}

func TestGetTokenFromEnvAcceptsAnyNumericExpiry(t *testing.T) {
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

			got, err := oidc.GetTokenFromEnv(context.Background(), nil)
			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}
}

func TestGetTokenFromEnvRejectsUnusableTokens(t *testing.T) {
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

			_, err := oidc.GetTokenFromEnv(context.Background(), nil)
			require.ErrorContains(t, err, test.want)
		})
	}
}

func TestGetTokenFromRequestPrefersTheHeader(t *testing.T) {
	want := jwt(time.Now().Add(time.Hour))
	t.Setenv("VERCEL_OIDC_TOKEN_FILE", writeTokenFile(t, jwt(time.Now().Add(2*time.Hour))))
	t.Setenv("VERCEL_OIDC_TOKEN", jwt(time.Now().Add(3*time.Hour)))

	got, err := oidc.GetTokenFromRequest(requestWithToken(" "+want+"\n"), nil)
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

// The environment is not read when the header has a token, so a token file that can't be read is not an error
func TestGetTokenFromRequestIgnoresTheEnvironmentWhenTheHeaderHasAToken(t *testing.T) {
	want := jwt(time.Now().Add(time.Hour))
	t.Setenv("VERCEL_OIDC_TOKEN_FILE", filepath.Join(t.TempDir(), "missing"))

	got, err := oidc.GetTokenFromRequest(requestWithToken(want), &oidc.GetTokenOptions{})
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestGetTokenFromRequestFallsBackToGetTokenFromEnv(t *testing.T) {
	headers := map[string]string{
		"no header":    "",
		"blank header": " ",
	}

	for name, header := range headers {
		t.Run(name, func(t *testing.T) {
			r := requestWithToken(header)

			t.Run("token file", func(t *testing.T) {
				want := jwt(time.Now().Add(time.Hour))
				t.Setenv("VERCEL_OIDC_TOKEN_FILE", writeTokenFile(t, want))
				t.Setenv("VERCEL_OIDC_TOKEN", "stale")

				got, err := oidc.GetTokenFromRequest(r, nil)
				require.NoError(t, err)
				assert.Equal(t, want, got)
			})

			t.Run("environment token", func(t *testing.T) {
				want := jwt(time.Now().Add(time.Hour))
				t.Setenv("VERCEL_OIDC_TOKEN_FILE", "")
				t.Setenv("VERCEL_OIDC_TOKEN", want)

				got, err := oidc.GetTokenFromRequest(r, nil)
				require.NoError(t, err)
				assert.Equal(t, want, got)
			})

			t.Run("missing token file", func(t *testing.T) {
				t.Setenv("VERCEL_OIDC_TOKEN_FILE", filepath.Join(t.TempDir(), "missing"))
				t.Setenv("VERCEL_OIDC_TOKEN", jwt(time.Now().Add(time.Hour)))

				_, err := oidc.GetTokenFromRequest(r, nil)
				require.ErrorIs(t, err, fs.ErrNotExist)
			})

			t.Run("no token", func(t *testing.T) {
				t.Setenv("VERCEL_OIDC_TOKEN_FILE", "")
				t.Setenv("VERCEL_OIDC_TOKEN", "")

				_, err := oidc.GetTokenFromRequest(r, nil)
				require.ErrorIs(t, err, oidc.ErrNoToken)
				require.ErrorContains(t, err, "the request has no x-vercel-oidc-token header")
			})
		})
	}
}

// A token in the header that can't be used is an error, and the environment token must not stand in for it
func TestGetTokenFromRequestRejectsUnusableHeaderTokens(t *testing.T) {
	tests := map[string]struct {
		header string
		want   string
	}{
		"expired":       {header: jwt(time.Now().Add(-time.Minute)), want: "the token in the x-vercel-oidc-token header expired at"},
		"not a JWT":     {header: "token", want: "the token in the x-vercel-oidc-token header is malformed"},
		"four segments": {header: jwt(time.Now().Add(time.Hour)) + ".extra", want: "the token in the x-vercel-oidc-token header is malformed"},
		"exp is zero":   {header: jwtWithPayload(`{"exp":0}`), want: "expired at 1970-01-01T00:00:00Z"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("VERCEL_OIDC_TOKEN_FILE", writeTokenFile(t, jwt(time.Now().Add(time.Hour))))
			t.Setenv("VERCEL_OIDC_TOKEN", jwt(time.Now().Add(time.Hour)))

			_, err := oidc.GetTokenFromRequest(requestWithToken(test.header), nil)
			require.ErrorContains(t, err, test.want)
		})
	}
}

func TestGetTokenFromRequestAcceptsAHeaderTokenWithoutAnExpiry(t *testing.T) {
	want := jwtWithPayload(`{}`)

	got, err := oidc.GetTokenFromRequest(requestWithToken(want), nil)
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestGetTokenFromRequestRequiresARequest(t *testing.T) {
	t.Setenv("VERCEL_OIDC_TOKEN_FILE", "")
	t.Setenv("VERCEL_OIDC_TOKEN", jwt(time.Now().Add(time.Hour)))

	_, err := oidc.GetTokenFromRequest(nil, nil)
	require.ErrorContains(t, err, "request is required")
}
