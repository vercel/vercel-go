package blob

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPresignUploadCreatesAVercelClientToken(t *testing.T) {
	client, transport := newMockClient(t)

	before := time.Now()
	upload, err := client.PresignUpload(t.Context(), "avatars/user.png", &PresignOptions{
		ContentType:         "image/png",
		AllowedContentTypes: []string{"image/png", "image/webp"},
		MaximumSizeInBytes:  1024,
		ExpiresIn:           15 * time.Minute,
		CacheControlMaxAge:  time.Minute,
		AllowOverwrite:      OverwriteAllow,
	})
	require.NoError(t, err)
	require.Equal(t, http.MethodPut, upload.Method)
	require.Equal(t, "https://api.example.test/blob?pathname=avatars%2Fuser.png", upload.URL)
	require.Equal(t, "public", upload.Headers.Get("X-Vercel-Blob-Access"))
	require.Equal(t, "image/png", upload.Headers.Get("X-Content-Type"))
	require.WithinRange(t, upload.ExpiresAt, before.Add(14*time.Minute), before.Add(16*time.Minute))

	// Decode the token to verify both its scope and its HMAC signature
	token := strings.TrimPrefix(upload.Headers.Get("Authorization"), "Bearer ")
	securedText := strings.TrimPrefix(token, "vercel_blob_client_storeid_")
	secured, err := base64.StdEncoding.DecodeString(securedText)
	require.NoError(t, err)
	parts := strings.SplitN(string(secured), ".", 2)
	require.Len(t, parts, 2)
	mac := hmac.New(sha256.New, []byte("vercel_blob_rw_storeid_secret"))
	_, _ = mac.Write([]byte(parts[1]))
	require.Equal(t, hex.EncodeToString(mac.Sum(nil)), parts[0])

	payloadJSON, err := base64.StdEncoding.DecodeString(parts[1])
	require.NoError(t, err)
	var payload clientTokenPayload
	err = json.Unmarshal(payloadJSON, &payload)
	require.NoError(t, err)
	require.Equal(t, "avatars/user.png", payload.Pathname)
	require.Equal(t, int64(1024), payload.MaximumSizeInBytes)
	require.Equal(t, "image/webp", payload.AllowedContentTypes[1])
	require.Equal(t, 60, payload.CacheControlMaxAge)
	transport.assertDone()
}

func TestPresignUploadSendsOnlyTheHeadersTheCallerDecided(t *testing.T) {
	// A presigned request carries the same options as a direct upload, so a field left at its zero value sends no header
	client, transport := newMockClient(t)

	for name, options := range map[string]*PresignOptions{"nil": nil, "zero": {}} {
		upload, err := client.PresignUpload(t.Context(), "a.txt", options)
		require.NoError(t, err, name)
		require.Equal(t, "public", upload.Headers.Get("X-Vercel-Blob-Access"), name)
		require.Equal(t, apiVersion, upload.Headers.Get("X-Api-Version"), name)
		for _, header := range []string{"X-Add-Random-Suffix", "X-Allow-Overwrite", "X-Content-Type", "X-Cache-Control-Max-Age", "X-If-Match"} {
			require.Empty(t, upload.Headers.Values(header), "%s: %s", name, header)
		}

		// The signed policy has no unset state, so the defaults sign as false and zero
		payload := decodeClientTokenPayload(t, strings.TrimPrefix(upload.Headers.Get("Authorization"), "Bearer "))
		require.False(t, payload.AddRandomSuffix, name)
		require.False(t, payload.AllowOverwrite, name)
		require.Zero(t, payload.CacheControlMaxAge, name)
	}

	// An explicit refusal still has to reach the service, which only a sent header does
	upload, err := client.PresignUpload(t.Context(), "a.txt", &PresignOptions{
		AddRandomSuffix: RandomSuffixDisabled,
		AllowOverwrite:  OverwriteDeny,
	})
	require.NoError(t, err)
	require.Equal(t, "0", upload.Headers.Get("X-Add-Random-Suffix"))
	require.Equal(t, "0", upload.Headers.Get("X-Allow-Overwrite"))
	payload := decodeClientTokenPayload(t, strings.TrimPrefix(upload.Headers.Get("Authorization"), "Bearer "))
	require.False(t, payload.AddRandomSuffix)
	require.False(t, payload.AllowOverwrite)
	transport.assertDone()
}

func TestCreateClientUploadTokenReportsItsExpiry(t *testing.T) {
	// The caller hands the token to a browser, which needs to know when it stops working
	client, transport := newMockClient(t)

	before := time.Now()
	uploadToken, err := client.CreateClientUploadToken(t.Context(), "a.txt", &PresignOptions{ExpiresIn: 30 * time.Minute})
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(uploadToken.Token, "vercel_blob_client_storeid_"))
	require.WithinRange(t, uploadToken.ExpiresAt, before.Add(29*time.Minute), before.Add(31*time.Minute))

	payload := decodeClientTokenPayload(t, uploadToken.Token)
	require.Equal(t, uploadToken.ExpiresAt.UnixMilli(), payload.ValidUntil)
	transport.assertDone()
}

func TestPresignValidationAvoidsCredentialResolution(t *testing.T) {
	tests := []struct {
		name      string
		pathname  string
		options   *PresignOptions
		parameter string
		errorText string
	}{
		{name: "empty pathname", pathname: "", parameter: "pathname", errorText: "pathname is required"},
		{name: "long pathname", pathname: strings.Repeat("a", maximumPathnameLength+1), parameter: "pathname", errorText: "pathname is too long"},
		{name: "double slash", pathname: "a//b", parameter: "pathname", errorText: `pathname cannot contain "//"`},
		{name: "negative maximum size", pathname: "a.txt", options: &PresignOptions{MaximumSizeInBytes: -1}, parameter: "PresignOptions.MaximumSizeInBytes", errorText: "MaximumSizeInBytes cannot be negative"},
		{name: "negative expiry", pathname: "a.txt", options: &PresignOptions{ExpiresIn: -time.Second}, parameter: "PresignOptions.ExpiresIn", errorText: "ExpiresIn cannot be negative"},
		{name: "negative cache age", pathname: "a.txt", options: &PresignOptions{CacheControlMaxAge: -time.Minute}, parameter: "PresignOptions.CacheControlMaxAge", errorText: "CacheControlMaxAge must be zero or at least one minute"},
		{name: "cache age under one minute", pathname: "a.txt", options: &PresignOptions{CacheControlMaxAge: time.Minute - time.Millisecond}, parameter: "PresignOptions.CacheControlMaxAge", errorText: "CacheControlMaxAge must be zero or at least one minute"},
		{name: "unknown overwrite", pathname: "a.txt", options: &PresignOptions{AllowOverwrite: Overwrite(9)}, parameter: "PresignOptions.AllowOverwrite", errorText: "AllowOverwrite must be OverwriteDefault, OverwriteAllow, or OverwriteDeny"},
		{name: "unknown random suffix", pathname: "a.txt", options: &PresignOptions{AddRandomSuffix: RandomSuffix(-1)}, parameter: "PresignOptions.AddRandomSuffix", errorText: "AddRandomSuffix must be RandomSuffixDefault, RandomSuffixEnabled, or RandomSuffixDisabled"},
		{name: "blank content type", pathname: "a.txt", options: &PresignOptions{AllowedContentTypes: []string{"text/plain", " "}}, parameter: "PresignOptions.AllowedContentTypes", errorText: "allowed content types cannot be empty"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// Invalid policy must not access credentials
			tokenCalls := 0
			client, err := NewFromTokenSource(func(context.Context) (string, error) {
				tokenCalls++
				return "vercel_blob_rw_storeid_secret", nil
			}, nil)
			require.NoError(t, err)

			_, err = client.CreateClientUploadToken(t.Context(), test.pathname, test.options)
			require.ErrorContains(t, err, test.errorText)
			require.ErrorIs(t, err, ErrInvalidInput)
			require.Zero(t, tokenCalls)

			var validationErr *ValidationError
			require.ErrorAs(t, err, &validationErr)
			require.Equal(t, test.parameter, validationErr.Parameter)
		})
	}
}

func TestClientUploadTokenRequiresSigningCredential(t *testing.T) {
	t.Run("missing token", func(t *testing.T) {
		// Reject a client that found no credential at all
		withoutEnvironmentOIDCCredential(t)
		t.Setenv(tokenEnvironment, "")
		client, err := NewFromEnv(nil)
		require.NoError(t, err)

		_, err = client.CreateClientUploadToken(t.Context(), "a.txt", nil)
		require.ErrorContains(t, err, "no token found")
	})

	t.Run("the platform credential alone cannot sign", func(t *testing.T) {
		// Signing needs a read-write token, which an OIDC credential is not
		t.Setenv(storeIDEnvironment, "store_environmentstore")
		t.Setenv(oidcTokenEnvironment, "oidc-token")
		t.Setenv(tokenEnvironment, "")
		client, err := NewFromEnv(nil)
		require.NoError(t, err)

		_, err = client.CreateClientUploadToken(t.Context(), "a.txt", nil)
		requireSigningRejection(t, err, oidcTokenEnvironment)
	})

	t.Run("the platform credential from a token file cannot sign", func(t *testing.T) {
		// The rejection names the variable that pointed at the file, because that is the configuration to change
		t.Setenv(storeIDEnvironment, "store_environmentstore")
		t.Setenv(oidcTokenEnvironment, "")
		t.Setenv(oidcTokenFileEnvironment, writeOIDCTokenFile(t, "oidc-token"))
		t.Setenv(tokenEnvironment, "")
		client, err := NewFromEnv(nil)
		require.NoError(t, err)

		_, err = client.CreateClientUploadToken(t.Context(), "a.txt", nil)
		requireSigningRejection(t, err, oidcTokenFileEnvironment)
	})

	t.Run("the OIDC token of a request cannot sign", func(t *testing.T) {
		// The rejection names the request, because the header is where the credential came from
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
		req.Header.Set("X-Vercel-Oidc-Token", "oidc-token")
		client, err := NewFromRequest(req, "store_configured", nil)
		require.NoError(t, err)

		_, err = client.CreateClientUploadToken(t.Context(), "a.txt", nil)
		requireSigningRejection(t, err, "r")
	})

	t.Run("the OIDC token NewFromRequest finds in the environment cannot sign", func(t *testing.T) {
		// Without the header the credential comes from the environment, which is what the rejection names
		t.Setenv(oidcTokenEnvironment, "oidc-token")
		client, err := NewFromRequest(httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil), "store_configured", nil)
		require.NoError(t, err)

		_, err = client.CreateClientUploadToken(t.Context(), "a.txt", nil)
		requireSigningRejection(t, err, oidcTokenEnvironment)
	})

	t.Run("a read-write token in the environment does not sign for an OIDC client", func(t *testing.T) {
		// The platform credential is the one the client authenticates with, so signing stays disabled rather than falling back to a token the deployment happens to expose
		t.Setenv(storeIDEnvironment, "store_sharedstore")
		t.Setenv(oidcTokenEnvironment, "oidc-token")
		// #nosec G101 -- not a secret
		t.Setenv(tokenEnvironment, "vercel_blob_rw_sharedstore_secret")
		client, err := NewFromEnv(nil)
		require.NoError(t, err)

		_, err = client.CreateClientUploadToken(t.Context(), "a.txt", nil)
		requireSigningRejection(t, err, oidcTokenEnvironment)
	})

	t.Run("a read-write token from the environment signs", func(t *testing.T) {
		// Nothing else authenticates this client, so the credential its requests use is a read-write token and signing is available
		withoutEnvironmentOIDCCredential(t)
		// #nosec G101 -- not a secret
		t.Setenv(tokenEnvironment, "vercel_blob_rw_environmentstore_secret")
		client, err := NewFromEnv(nil)
		require.NoError(t, err)

		// The capability the recipient receives is scoped to the store the client itself addresses
		uploadToken, err := client.CreateClientUploadToken(t.Context(), "a.txt", nil)
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(uploadToken.Token, clientTokenPrefix+"environmentstore_"))
	})

	t.Run("a token source cannot sign for another store", func(t *testing.T) {
		// The client sees no token at all until the source supplies one, so the store the token names is only knowable here
		client, err := NewFromTokenSource(func(context.Context) (string, error) {
			// #nosec G101 -- not a secret
			return "vercel_blob_rw_tokenstore_secret", nil
		}, &NewFromTokenSourceOptions{StoreID: "store_sourcestore"})
		require.NoError(t, err)

		_, err = client.CreateClientUploadToken(t.Context(), "a.txt", nil)
		var validationErr *ValidationError
		require.ErrorAs(t, err, &validationErr)
		require.Equal(t, "source", validationErr.Parameter)
		require.ErrorContains(t, err, "addresses store tokenstore while the client addresses store sourcestore")
	})

	t.Run("a token source returning OIDC tokens cannot sign", func(t *testing.T) {
		// The store is configured, so the rejection is about the credential rather than the store it lacks
		client, err := NewFromTokenSource(func(context.Context) (string, error) {
			return "oidc-token", nil
		}, &NewFromTokenSourceOptions{StoreID: "store_configured"})
		require.NoError(t, err)

		_, err = client.CreateClientUploadToken(t.Context(), "a.txt", nil)
		requireSigningRejection(t, err, "source")
	})

	t.Run("a token source returning OIDC tokens without a store is rejected first", func(t *testing.T) {
		// Resolving the credential already fails, because no request could address a store either
		client, err := NewFromTokenSource(func(context.Context) (string, error) {
			return "oidc-token", nil
		}, nil)
		require.NoError(t, err)

		_, err = client.CreateClientUploadToken(t.Context(), "a.txt", nil)
		var validationErr *ValidationError
		require.ErrorAs(t, err, &validationErr)
		require.Equal(t, "NewFromTokenSourceOptions.StoreID", validationErr.Parameter)
	})

	t.Run("token source error", func(t *testing.T) {
		// Signing resolves the credential the same way a request does, so a failing source fails the signature
		sourceErr := errors.New("source failed")
		client, err := NewFromTokenSource(func(context.Context) (string, error) {
			return "", sourceErr
		}, nil)
		require.NoError(t, err)

		_, err = client.CreateClientUploadToken(t.Context(), "a.txt", nil)
		require.ErrorIs(t, err, sourceErr)
	})

	tests := []struct {
		name  string
		token string
	}{
		{name: "OIDC token", token: "oidc-token"},
		{name: "missing secret segment", token: "vercel_blob_rw_storeid"}, // #nosec G101 -- intentionally malformed test credential
		{name: "empty secret segment", token: "vercel_blob_rw_storeid_"},  // #nosec G101 -- intentionally malformed test credential
		{name: "empty store segment", token: "vercel_blob_rw__secret"},    // #nosec G101 -- intentionally malformed test credential
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// Only complete read-write tokens can sign a client token
			client, err := NewFromToken(test.token, nil)
			require.NoError(t, err)

			_, err = client.CreateClientUploadToken(t.Context(), "a.txt", nil)
			requireSigningRejection(t, err, "token")
		})
	}
}

// requireSigningRejection asserts that a client could not sign, naming the credential it was created with
func requireSigningRejection(t *testing.T, err error, credential string) {
	t.Helper()

	require.ErrorContains(t, err, "require a Vercel Blob read-write token")
	var validationErr *ValidationError
	require.ErrorAs(t, err, &validationErr)
	require.Equal(t, credential, validationErr.Parameter)
}

func TestPresignOptionsAllowedContentTypesAreCopied(t *testing.T) {
	// The policy is validated before it is signed, so a caller changing its slice in between must not change what gets signed
	allowedContentTypes := []string{"image/png", "image/webp"}
	config := newPresignConfig(&PresignOptions{AllowedContentTypes: allowedContentTypes})
	allowedContentTypes[0] = " "

	require.Equal(t, []string{"image/png", "image/webp"}, config.allowedContentTypes)
	require.NoError(t, validatePresign("a.txt", &config))
}

func TestPresignUploadAppliesDefaultPolicyAndEncodesPathname(t *testing.T) {
	// Create a default-expiry policy with a pathname that requires query encoding
	client, transport := newMockClientWithAccess(t, AccessPrivate)
	pathname := "reports/a b?#.json"
	before := time.Now()
	upload, err := client.PresignUpload(t.Context(), pathname, &PresignOptions{
		ContentType:        "application/json",
		CacheControlMaxAge: 2 * time.Minute,
		AddRandomSuffix:    RandomSuffixEnabled,
		AllowOverwrite:     OverwriteAllow,
	})
	require.NoError(t, err)

	// Verify request headers and the default one-hour expiry
	parsedURL, err := url.Parse(upload.URL)
	require.NoError(t, err)
	require.Equal(t, pathname, parsedURL.Query().Get("pathname"))
	require.Equal(t, "private", upload.Headers.Get("X-Vercel-Blob-Access"))
	require.Equal(t, "1", upload.Headers.Get("X-Add-Random-Suffix"))
	require.Equal(t, "1", upload.Headers.Get("X-Allow-Overwrite"))
	require.Equal(t, "120", upload.Headers.Get("X-Cache-Control-Max-Age"))
	require.WithinRange(t, upload.ExpiresAt, before.Add(59*time.Minute), before.Add(61*time.Minute))

	// Decode the signed policy to verify its defaulted fields
	token := strings.TrimPrefix(upload.Headers.Get("Authorization"), "Bearer ")
	payload := decodeClientTokenPayload(t, token)
	require.Equal(t, pathname, payload.Pathname)
	require.Equal(t, []string{"application/json"}, payload.AllowedContentTypes)
	require.Equal(t, upload.ExpiresAt.UnixMilli(), payload.ValidUntil)
	require.True(t, payload.AddRandomSuffix)
	require.True(t, payload.AllowOverwrite)
	require.Equal(t, 120, payload.CacheControlMaxAge)
	transport.assertDone()
}

func decodeClientTokenPayload(t *testing.T, token string) clientTokenPayload {
	t.Helper()

	// Unwrap the signed token and decode its policy payload
	require.True(t, strings.HasPrefix(token, clientTokenPrefix), "token %q is a client upload token", token)
	_, securedText, separated := strings.Cut(strings.TrimPrefix(token, clientTokenPrefix), "_")
	require.True(t, separated, "token %q names the store it is scoped to", token)
	secured, err := base64.StdEncoding.DecodeString(securedText)
	require.NoError(t, err)
	parts := strings.SplitN(string(secured), ".", 2)
	require.Len(t, parts, 2)
	payloadJSON, err := base64.StdEncoding.DecodeString(parts[1])
	require.NoError(t, err)
	var payload clientTokenPayload
	err = json.Unmarshal(payloadJSON, &payload)
	require.NoError(t, err)

	return payload
}
