//go:build token_test

package blob

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// executePresignedUpload performs the direct upload a browser client would send with a signed token
func executePresignedUpload(t *testing.T, ctx context.Context, upload PresignedUpload, overridePathname string, body []byte) (PutResult, error) {
	t.Helper()

	// A pathname outside the signed policy is expressed by rewriting the query of the presigned URL
	requestURL := upload.URL
	if overridePathname != "" {
		parsed, err := url.Parse(upload.URL)
		require.NoError(t, err)

		query := parsed.Query()
		query.Set("pathname", overridePathname)
		parsed.RawQuery = query.Encode()
		requestURL = parsed.String()
	}

	req, err := http.NewRequestWithContext(ctx, upload.Method, requestURL, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header = upload.Headers.Clone()
	req.ContentLength = int64(len(body))

	res, err := newIntegrationHTTPClient().Do(req)
	require.NoError(t, err)
	//nolint:errcheck // The body is fully consumed before this returns
	defer res.Body.Close()

	// Classify rejections exactly as the client classifies its own responses
	if res.StatusCode < http.StatusOK || res.StatusCode >= http.StatusMultipleChoices {
		return PutResult{}, responseError(res, errorDetail{target: requestURL})
	}

	var result PutResult
	err = json.NewDecoder(res.Body).Decode(&result)
	require.NoError(t, err)

	return result, nil
}

func TestIntegrationPresignedUploadStoresContent(t *testing.T) {
	for _, store := range requireStores(t) {
		t.Run(store.name, func(t *testing.T) {
			client := newStoreClient(t, store)
			ctx := testContext(t)
			data := []byte(`{"presigned":true}`)
			pathname := testPathname(t, "presigned.json")

			upload, err := client.PresignUpload(ctx, pathname, &PresignOptions{
				ContentType:         "application/json",
				AllowedContentTypes: []string{"application/json"},
				MaximumSizeInBytes:  1 << 20,
				ExpiresIn:           10 * time.Minute,
				CacheControlMaxAge:  5 * time.Minute,
			})
			require.NoError(t, err)

			// The caller must be able to forward the request verbatim
			require.Equal(t, http.MethodPut, upload.Method)
			parsed, err := url.Parse(upload.URL)
			require.NoError(t, err)
			require.Equal(t, pathname, parsed.Query().Get("pathname"))
			require.True(t, strings.HasPrefix(upload.Headers.Get("Authorization"), "Bearer vercel_blob_client_"))
			require.Equal(t, string(store.access), upload.Headers.Get("X-Vercel-Blob-Access"))
			require.Equal(t, "application/json", upload.Headers.Get("X-Content-Type"))
			require.Equal(t, "300", upload.Headers.Get("X-Cache-Control-Max-Age"))
			require.WithinDuration(t, time.Now().Add(10*time.Minute), upload.ExpiresAt, time.Minute)

			result, err := executePresignedUpload(t, ctx, upload, "", data)
			require.NoError(t, err)
			deleteOnCleanup(t, ctx, client, result.URL)
			require.Equal(t, pathname, result.Pathname)

			// The object the signed request created is a normal blob
			requireObjectContent(t, ctx, client, store, result.URL, data)
			head, err := client.Head(ctx, result.URL, nil)
			require.NoError(t, err)
			require.Equal(t, "application/json", head.ContentType)
			require.Contains(t, head.CacheControl, "max-age=300")
		})
	}
}

// requirePolicyRejection asserts the service refused an upload for the reason its message names
//
// Every policy violation comes back as "forbidden" rather than a code of its own, so the message is what tells the four apart
func requirePolicyRejection(t *testing.T, err error, reason string) {
	t.Helper()

	blobError := requireBlobError(t, err)
	require.ErrorIs(t, err, ErrAccess)
	require.Equal(t, "forbidden", blobError.Code)
	require.Contains(t, blobError.Message, reason)
}

func TestIntegrationPresignedUploadEnforcesItsPolicy(t *testing.T) {
	for _, store := range requireStores(t) {
		t.Run(store.name, func(t *testing.T) {
			client := newStoreClient(t, store)
			t.Run("content type", func(t *testing.T) {
				ctx := testContext(t)
				pathname := testPathname(t, "policy.json")

				// The signed policy allows plain text while the request declares JSON
				upload, err := client.PresignUpload(ctx, pathname, &PresignOptions{
					ContentType:         "application/json",
					AllowedContentTypes: []string{"text/plain"},
					ExpiresIn:           10 * time.Minute,
				})
				require.NoError(t, err)

				_, err = executePresignedUpload(t, ctx, upload, "", []byte(`{"rejected":true}`))
				requirePolicyRejection(t, err, `"contentType" application/json is not allowed`)
			})

			t.Run("maximum size", func(t *testing.T) {
				ctx := testContext(t)
				pathname := testPathname(t, "policy.bin")

				upload, err := client.PresignUpload(ctx, pathname, &PresignOptions{
					ContentType:        "application/octet-stream",
					MaximumSizeInBytes: 16,
					ExpiresIn:          10 * time.Minute,
				})
				require.NoError(t, err)

				_, err = executePresignedUpload(t, ctx, upload, "", randomData(t, 4<<10))
				requirePolicyRejection(t, err, "the file length cannot be greater than 16 bytes")
			})

			t.Run("pathname", func(t *testing.T) {
				ctx := testContext(t)
				pathname := testPathname(t, "signed.txt")

				upload, err := client.PresignUpload(ctx, pathname, &PresignOptions{
					ContentType: "text/plain",
					ExpiresIn:   10 * time.Minute,
				})
				require.NoError(t, err)

				// The token is scoped to one pathname, so a different destination must be rejected
				_, err = executePresignedUpload(t, ctx, upload, testPathname(t, "unsigned.txt"), []byte("rejected"))
				requirePolicyRejection(t, err, "does not match the token payload")
			})

			t.Run("expiry", func(t *testing.T) {
				ctx := testContext(t)
				pathname := testPathname(t, "expired.txt")

				upload, err := client.PresignUpload(ctx, pathname, &PresignOptions{
					ContentType: "text/plain",
					ExpiresIn:   time.Millisecond,
				})
				require.NoError(t, err)

				// Wait past the signed validity window before using the token
				time.Sleep(2 * time.Second)

				_, err = executePresignedUpload(t, ctx, upload, "", []byte("rejected"))
				requirePolicyRejection(t, err, "Token expired")
			})
		})
	}
}

func TestIntegrationClientUploadTokenIsScopedToTheStore(t *testing.T) {
	for _, store := range requireStores(t) {
		t.Run(store.name, func(t *testing.T) {
			client := newStoreClient(t, store)
			ctx := testContext(t)
			pathname := testPathname(t, "scoped.bin")

			uploadToken, err := client.CreateClientUploadToken(ctx, pathname, &PresignOptions{
				ContentType:        "application/octet-stream",
				MaximumSizeInBytes: 4 << 20,
				ExpiresIn:          30 * time.Minute,
			})
			require.NoError(t, err)

			// The client token identifies the store without exposing the read-write secret
			require.True(t, strings.HasPrefix(uploadToken.Token, "vercel_blob_client_"+client.StoreID()+"_"), "token %q is scoped to the store", uploadToken.Token)
			require.NotContains(t, uploadToken.Token, store.token)
			require.WithinDuration(t, time.Now().Add(30*time.Minute), uploadToken.ExpiresAt, time.Minute)

			payload := decodeClientTokenPayload(t, uploadToken.Token)
			require.Equal(t, pathname, payload.Pathname)
			require.Equal(t, []string{"application/octet-stream"}, payload.AllowedContentTypes)
			require.Equal(t, int64(4<<20), payload.MaximumSizeInBytes)
			require.Equal(t, uploadToken.ExpiresAt.UnixMilli(), payload.ValidUntil)
		})
	}
}
