package blob

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestMultipartUploaderStreamsParts(t *testing.T) {
	client, transport := newMockClientWithAccess(t, AccessPrivate,
		func(req *http.Request) *http.Response {
			require.Equal(t, "create", req.Header.Get("X-Mpu-Action"))
			require.Equal(t, "archives/data.bin", req.URL.Query().Get("pathname"))
			require.Equal(t, "private", req.Header.Get("X-Vercel-Blob-Access"))
			require.Equal(t, "application/octet-stream", req.Header.Get("X-Content-Type"))
			return mockResponse(http.StatusOK, `{"key":"opaque/key","uploadId":"upload-1"}`, nil)
		},
		func(req *http.Request) *http.Response {
			require.Equal(t, "upload", req.Header.Get("X-Mpu-Action"))
			require.Equal(t, "upload-1", req.Header.Get("X-Mpu-Upload-Id"))
			require.Equal(t, "opaque%2Fkey", req.Header.Get("X-Mpu-Key"))
			require.Equal(t, "1", req.Header.Get("X-Mpu-Part-Number"))
			require.Zero(t, req.ContentLength)
			body, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			require.Equal(t, "part-one", string(body))
			return mockResponse(http.StatusOK, `{"etag":"etag-1"}`, nil)
		},
		func(req *http.Request) *http.Response {
			require.Equal(t, "upload", req.Header.Get("X-Mpu-Action"))
			require.Equal(t, "2", req.Header.Get("X-Mpu-Part-Number"))
			require.Equal(t, int64(len("part-two")), req.ContentLength)
			return mockResponse(http.StatusOK, `{"etag":"etag-2"}`, nil)
		},
		func(req *http.Request) *http.Response {
			require.Equal(t, "complete", req.Header.Get("X-Mpu-Action"))
			body, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			var parts []UploadedPart
			err = json.Unmarshal(body, &parts)
			require.NoError(t, err)
			require.Len(t, parts, 2)
			require.Equal(t, "etag-2", parts[1].ETag)
			return mockResponse(http.StatusOK, `{"url":"https://storeid.private.blob.vercel-storage.com/archives/data.bin","pathname":"archives/data.bin","etag":"complete-etag"}`, nil)
		},
	)

	uploader, err := client.NewMultipartUploader(t.Context(), "archives/data.bin", &MultipartOptions{ContentType: "application/octet-stream"})
	require.NoError(t, err)
	require.Equal(t, MultipartUpload{Key: "opaque/key", UploadID: "upload-1"}, uploader.Upload())

	first, err := uploader.UploadPartStream(t.Context(), 1, &oneByteReader{value: "part-one"})
	require.NoError(t, err)
	second, err := uploader.UploadPart(t.Context(), 2, []byte("part-two"))
	require.NoError(t, err)
	result, err := uploader.Complete(t.Context(), []UploadedPart{first.UploadedPart, second.UploadedPart})
	require.NoError(t, err)
	require.Equal(t, "complete-etag", result.ETag)
	transport.assertDone()
}

func TestResumeMultipartUploaderRebindsAnExistingUpload(t *testing.T) {
	// Another process can hand over the identifiers and the resumed uploader keeps using them
	upload := MultipartUpload{Key: "opaque/key", UploadID: "upload-1"}
	client, transport := newMockClient(t,
		func(req *http.Request) *http.Response {
			require.Equal(t, "upload", req.Header.Get("X-Mpu-Action"))
			require.Equal(t, "upload-1", req.Header.Get("X-Mpu-Upload-Id"))
			require.Equal(t, "opaque%2Fkey", req.Header.Get("X-Mpu-Key"))
			require.Equal(t, "3", req.Header.Get("X-Mpu-Part-Number"))
			return mockResponse(http.StatusOK, `{"etag":"etag-3"}`, nil)
		},
		func(req *http.Request) *http.Response {
			require.Equal(t, "complete", req.Header.Get("X-Mpu-Action"))
			return mockResponse(http.StatusOK, `{"pathname":"data.bin","etag":"complete-etag"}`, nil)
		},
	)

	uploader, err := client.ResumeMultipartUploader("data.bin", upload, nil)
	require.NoError(t, err)
	require.Equal(t, upload, uploader.Upload())

	part, err := uploader.UploadPart(t.Context(), 3, []byte("part-three"))
	require.NoError(t, err)
	require.Equal(t, "etag-3", part.ETag)
	result, err := uploader.Complete(t.Context(), []UploadedPart{part.UploadedPart})
	require.NoError(t, err)
	require.Equal(t, "complete-etag", result.ETag)
	transport.assertDone()
}

func TestMultipartUploaderKeepsTheOptionsItWasGiven(t *testing.T) {
	// Every lifecycle request carries the policy the upload was created with, so the caller can reuse its struct while an upload is in flight
	requireOriginalPolicy := func(t *testing.T, req *http.Request) {
		t.Helper()

		require.Equal(t, "application/octet-stream", req.Header.Get("X-Content-Type"))
		require.Equal(t, "120", req.Header.Get("X-Cache-Control-Max-Age"))
		require.Equal(t, "1", req.Header.Get("X-Allow-Overwrite"))
		require.Equal(t, "0", req.Header.Get("X-Add-Random-Suffix"))
	}
	newOptions := func() *MultipartOptions {
		return &MultipartOptions{
			ContentType:        "application/octet-stream",
			CacheControlMaxAge: 2 * time.Minute,
			AddRandomSuffix:    RandomSuffixDisabled,
			AllowOverwrite:     OverwriteAllow,
			IfMatch:            "etag",
		}
	}
	mutate := func(options *MultipartOptions) {
		options.ContentType = "text/plain"
		options.CacheControlMaxAge = 0
		options.AddRandomSuffix = RandomSuffixEnabled
		options.AllowOverwrite = OverwriteDeny
		options.IfMatch = "other-etag"
	}

	t.Run("started", func(t *testing.T) {
		client, transport := newMockClient(t,
			func(req *http.Request) *http.Response {
				requireOriginalPolicy(t, req)
				require.Equal(t, "etag", req.Header.Get("X-If-Match"))
				return mockResponse(http.StatusOK, `{"key":"key","uploadId":"upload"}`, nil)
			},
			func(req *http.Request) *http.Response {
				requireOriginalPolicy(t, req)
				return mockResponse(http.StatusOK, `{"etag":"part-etag"}`, nil)
			},
			func(req *http.Request) *http.Response {
				requireOriginalPolicy(t, req)
				require.Equal(t, "etag", req.Header.Get("X-If-Match"))
				return mockResponse(http.StatusOK, `{"pathname":"data.bin","etag":"complete"}`, nil)
			},
		)
		options := newOptions()
		uploader, err := client.NewMultipartUploader(t.Context(), "data.bin", options)
		require.NoError(t, err)
		mutate(options)

		part, err := uploader.UploadPart(t.Context(), 1, []byte("part"))
		require.NoError(t, err)
		_, err = uploader.Complete(t.Context(), []UploadedPart{part.UploadedPart})
		require.NoError(t, err)
		transport.assertDone()
	})

	t.Run("resumed", func(t *testing.T) {
		client, transport := newMockClient(t,
			func(req *http.Request) *http.Response {
				requireOriginalPolicy(t, req)
				return mockResponse(http.StatusOK, `{"etag":"part-etag"}`, nil)
			},
			func(req *http.Request) *http.Response {
				requireOriginalPolicy(t, req)
				require.Equal(t, "etag", req.Header.Get("X-If-Match"))
				return mockResponse(http.StatusOK, `{"pathname":"data.bin","etag":"complete"}`, nil)
			},
		)
		options := newOptions()
		uploader, err := client.ResumeMultipartUploader("data.bin", MultipartUpload{Key: "key", UploadID: "upload"}, options)
		require.NoError(t, err)
		mutate(options)

		part, err := uploader.UploadPart(t.Context(), 1, []byte("part"))
		require.NoError(t, err)
		_, err = uploader.Complete(t.Context(), []UploadedPart{part.UploadedPart})
		require.NoError(t, err)
		transport.assertDone()
	})
}

func TestMultipartUploaderSendsNoOptionalHeadersForZeroOptions(t *testing.T) {
	// A nil options pointer and a zero struct both leave every optional behavior to the service
	for name, options := range map[string]*MultipartOptions{"nil": nil, "zero": {}} {
		t.Run(name, func(t *testing.T) {
			client, transport := newMockClient(t, func(req *http.Request) *http.Response {
				require.Equal(t, "public", req.Header.Get("X-Vercel-Blob-Access"))
				for _, header := range []string{"X-Content-Type", "X-Cache-Control-Max-Age", "X-Add-Random-Suffix", "X-Allow-Overwrite", "X-If-Match"} {
					require.Empty(t, req.Header.Values(header), header)
				}
				return mockResponse(http.StatusOK, `{"key":"key","uploadId":"upload"}`, nil)
			})

			_, err := client.NewMultipartUploader(t.Context(), "data.bin", options)
			require.NoError(t, err)
			transport.assertDone()
		})
	}
}

func TestMultipartValidationAvoidsRequestsAndBodyReads(t *testing.T) {
	validUpload := MultipartUpload{Key: "key", UploadID: "upload"}
	tests := []struct {
		name      string
		call      func(*Client, io.Reader) error
		parameter string
		errorText string
	}{
		{
			name: "invalid pathname at construction",
			call: func(client *Client, _ io.Reader) error {
				_, err := client.NewMultipartUploader(t.Context(), "a//b", &MultipartOptions{ContentType: "text/plain"})
				return err
			},
			parameter: "pathname",
			errorText: `pathname cannot contain "//"`,
		},
		{
			name: "IfMatch without overwrite at construction",
			call: func(client *Client, _ io.Reader) error {
				_, err := client.NewMultipartUploader(t.Context(), "a.bin", &MultipartOptions{IfMatch: "etag"})
				return err
			},
			parameter: "MultipartOptions.IfMatch",
			errorText: "IfMatch requires AllowOverwrite set to OverwriteAllow",
		},
		{
			name: "IfMatch with denied overwrite at construction",
			call: func(client *Client, _ io.Reader) error {
				_, err := client.NewMultipartUploader(t.Context(), "a.bin", &MultipartOptions{IfMatch: "etag", AllowOverwrite: OverwriteDeny})
				return err
			},
			parameter: "MultipartOptions.IfMatch",
			errorText: "IfMatch requires AllowOverwrite set to OverwriteAllow",
		},
		{
			name: "cache max age under one minute at construction",
			call: func(client *Client, _ io.Reader) error {
				_, err := client.NewMultipartUploader(t.Context(), "a.bin", &MultipartOptions{CacheControlMaxAge: 59 * time.Second})
				return err
			},
			parameter: "MultipartOptions.CacheControlMaxAge",
			errorText: "CacheControlMaxAge must be zero or at least one minute",
		},
		{
			name: "negative cache max age at construction",
			call: func(client *Client, _ io.Reader) error {
				_, err := client.NewMultipartUploader(t.Context(), "a.bin", &MultipartOptions{CacheControlMaxAge: -time.Minute})
				return err
			},
			parameter: "MultipartOptions.CacheControlMaxAge",
			errorText: "CacheControlMaxAge must be zero or at least one minute",
		},
		{
			name: "unknown overwrite at construction",
			call: func(client *Client, _ io.Reader) error {
				_, err := client.NewMultipartUploader(t.Context(), "a.bin", &MultipartOptions{AllowOverwrite: Overwrite(9)})
				return err
			},
			parameter: "MultipartOptions.AllowOverwrite",
			errorText: "AllowOverwrite must be OverwriteDefault, OverwriteAllow, or OverwriteDeny",
		},
		{
			name: "unknown random suffix at construction",
			call: func(client *Client, _ io.Reader) error {
				_, err := client.NewMultipartUploader(t.Context(), "a.bin", &MultipartOptions{AddRandomSuffix: RandomSuffix(-1)})
				return err
			},
			parameter: "MultipartOptions.AddRandomSuffix",
			errorText: "AddRandomSuffix must be RandomSuffixDefault, RandomSuffixEnabled, or RandomSuffixDisabled",
		},
		{
			name: "resumed invalid pathname",
			call: func(client *Client, _ io.Reader) error {
				_, err := client.ResumeMultipartUploader("a//b", validUpload, nil)
				return err
			},
			parameter: "pathname",
			errorText: `pathname cannot contain "//"`,
		},
		{
			name: "resumed IfMatch without overwrite",
			call: func(client *Client, _ io.Reader) error {
				_, err := client.ResumeMultipartUploader("a.bin", validUpload, &MultipartOptions{IfMatch: "etag"})
				return err
			},
			parameter: "MultipartOptions.IfMatch",
			errorText: "IfMatch requires AllowOverwrite set to OverwriteAllow",
		},
		{
			name: "resumed unknown overwrite",
			call: func(client *Client, _ io.Reader) error {
				_, err := client.ResumeMultipartUploader("a.bin", validUpload, &MultipartOptions{AllowOverwrite: Overwrite(9)})
				return err
			},
			parameter: "MultipartOptions.AllowOverwrite",
			errorText: "AllowOverwrite must be OverwriteDefault, OverwriteAllow, or OverwriteDeny",
		},
		{
			name: "missing upload ID",
			call: func(client *Client, _ io.Reader) error {
				_, err := client.ResumeMultipartUploader("a.bin", MultipartUpload{Key: "key"}, nil)
				return err
			},
			parameter: "upload",
			errorText: "multipart UploadID is required",
		},
		{
			name: "missing key",
			call: func(client *Client, _ io.Reader) error {
				_, err := client.ResumeMultipartUploader("a.bin", MultipartUpload{UploadID: "upload"}, nil)
				return err
			},
			parameter: "upload",
			errorText: "multipart Key is required",
		},
		{
			name: "nil part stream",
			call: func(client *Client, _ io.Reader) error {
				uploader, err := client.ResumeMultipartUploader("a.bin", validUpload, nil)
				require.NoError(t, err)
				_, err = uploader.UploadPartStream(t.Context(), 1, nil)
				return err
			},
			parameter: "body",
			errorText: "part body is required",
		},
		{
			name: "invalid part number",
			call: func(client *Client, body io.Reader) error {
				uploader, err := client.ResumeMultipartUploader("a.bin", validUpload, nil)
				require.NoError(t, err)
				_, err = uploader.UploadPartStream(t.Context(), 0, body)
				return err
			},
			parameter: "partNumber",
			errorText: "multipart part number must be positive",
		},
		{
			name: "empty completion",
			call: func(client *Client, _ io.Reader) error {
				uploader, err := client.ResumeMultipartUploader("a.bin", validUpload, nil)
				require.NoError(t, err)
				_, err = uploader.Complete(t.Context(), nil)
				return err
			},
			parameter: "parts",
			errorText: "at least one multipart part is required",
		},
		{
			name: "invalid completed part number",
			call: func(client *Client, _ io.Reader) error {
				uploader, err := client.ResumeMultipartUploader("a.bin", validUpload, nil)
				require.NoError(t, err)
				_, err = uploader.Complete(t.Context(), []UploadedPart{{ETag: "etag"}})
				return err
			},
			parameter: "parts",
			errorText: "every multipart part requires",
		},
		{
			name: "missing completed part ETag",
			call: func(client *Client, _ io.Reader) error {
				uploader, err := client.ResumeMultipartUploader("a.bin", validUpload, nil)
				require.NoError(t, err)
				_, err = uploader.Complete(t.Context(), []UploadedPart{{PartNumber: 1}})
				return err
			},
			parameter: "parts",
			errorText: "every multipart part requires",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// Reject incomplete multipart metadata before reading or sending
			client, transport := newMockClient(t)
			body := &countingReader{reader: strings.NewReader("part")}
			err := test.call(client, body)

			require.ErrorContains(t, err, test.errorText)
			require.ErrorIs(t, err, ErrInvalidInput)
			require.Zero(t, body.readCalls)

			var validationErr *ValidationError
			require.ErrorAs(t, err, &validationErr)
			require.Equal(t, test.parameter, validationErr.Parameter)
			transport.assertDone()
		})
	}
}

func TestResumeMultipartUploaderRejectsBeforeReturningAnUploader(t *testing.T) {
	// A rejected resume hands back no uploader, so no part can be sent to identifiers the service would refuse
	client, transport := newMockClient(t)
	uploader, err := client.ResumeMultipartUploader("a.bin", MultipartUpload{Key: "key"}, nil)

	require.Nil(t, uploader)
	require.ErrorContains(t, err, "multipart UploadID is required")
	transport.assertDone()
}

func TestPutMultipartSplitsAtExactPartBoundaries(t *testing.T) {
	tests := []struct {
		name string
		size int
	}{
		{name: "empty", size: 0},
		{name: "below boundary", size: multipartPartSize - 1},
		{name: "exact boundary", size: multipartPartSize},
		{name: "above boundary", size: multipartPartSize + 1},
		{name: "two exact parts", size: 2 * multipartPartSize},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// Record each uploaded part and the final completion document
			data := bytes.Repeat([]byte{0x5a}, test.size)
			expectedHash := sha256.Sum256(data)
			uploadedHash := sha256.New()
			partSizes := make([]int, 0)
			partNumbers := make([]int, 0)
			completedParts := make([]UploadedPart, 0)
			transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				action := req.Header.Get("X-Mpu-Action")
				switch action {
				case "create":
					return mockResponse(http.StatusOK, `{"key":"key","uploadId":"upload"}`, nil), nil
				case "upload":
					partNumber := len(partNumbers) + 1
					require.Equal(t, strconv.Itoa(partNumber), req.Header.Get("X-Mpu-Part-Number"))
					readCount, err := io.Copy(uploadedHash, req.Body)
					require.NoError(t, err)
					require.Equal(t, readCount, req.ContentLength)
					partSizes = append(partSizes, int(readCount))
					partNumbers = append(partNumbers, partNumber)
					return mockResponse(http.StatusOK, fmt.Sprintf(`{"etag":"etag-%d"}`, partNumber), nil), nil
				case "complete":
					err := json.NewDecoder(req.Body).Decode(&completedParts)
					require.NoError(t, err)
					return mockResponse(http.StatusOK, `{"pathname":"data.bin","etag":"complete"}`, nil), nil
				default:
					return nil, fmt.Errorf("unexpected multipart action %q", action)
				}
			})
			// #nosec G101 -- not a secret
			client, err := NewFromToken("vercel_blob_rw_storeid_secret", &ClientOptions{
				HTTPClient: &http.Client{Transport: transport},
				APIURL:     "https://api.example.test/blob",
			})
			require.NoError(t, err)

			// Upload the complete source through automatic multipart mode
			result, err := client.Put(t.Context(), "data.bin", data, &PutOptions{Multipart: true})
			require.NoError(t, err)
			require.Equal(t, "complete", result.ETag)

			// No boundary may add, lose, reorder, or duplicate bytes
			expectedSizes := multipartSizes(test.size)
			require.Equal(t, expectedSizes, partSizes)
			require.Equal(t, expectedHash[:], uploadedHash.Sum(nil))
			require.Len(t, completedParts, len(expectedSizes))
			for index, part := range completedParts {
				require.Equal(t, index+1, part.PartNumber)
				require.Equal(t, fmt.Sprintf("etag-%d", index+1), part.ETag)
			}
		})
	}
}

func TestPutMultipartFailureSequencing(t *testing.T) {
	t.Run("create failure", func(t *testing.T) {
		// Creation failure must not consume a non-repeatable source
		body := &countingReader{reader: strings.NewReader("content")}
		events := make([]UploadProgress, 0)
		client, transport := newMockClient(t, func(req *http.Request) *http.Response {
			require.Equal(t, "create", req.Header.Get("X-Mpu-Action"))
			return mockResponse(http.StatusServiceUnavailable, `{"error":{"code":"service_unavailable"}}`, nil)
		})
		client.retries = 0
		_, err := client.PutStream(t.Context(), "data.bin", body, &PutOptions{
			Multipart: true,
			OnUploadProgress: func(progress UploadProgress) {
				events = append(events, progress)
			},
		})

		require.ErrorIs(t, err, ErrServiceUnavailable)
		require.Zero(t, body.bytesRead)
		requireNoCompletionProgress(t, events)
		transport.assertDone()
	})

	t.Run("part failure", func(t *testing.T) {
		// A rejected part stops before reading the next part or completing
		body := &countingReader{reader: bytes.NewReader(make([]byte, multipartPartSize+1))}
		events := make([]UploadProgress, 0)
		client, transport := newMockClient(t,
			func(_ *http.Request) *http.Response {
				return mockResponse(http.StatusOK, `{"key":"key","uploadId":"upload"}`, nil)
			},
			func(req *http.Request) *http.Response {
				require.Equal(t, "upload", req.Header.Get("X-Mpu-Action"))
				return mockResponse(http.StatusServiceUnavailable, `{"error":{"code":"service_unavailable"}}`, nil)
			},
		)
		client.retries = 0
		_, err := client.PutStream(t.Context(), "data.bin", body, &PutOptions{
			Multipart: true,
			OnUploadProgress: func(progress UploadProgress) {
				events = append(events, progress)
			},
		})

		require.ErrorIs(t, err, ErrServiceUnavailable)
		require.Equal(t, multipartPartSize, body.bytesRead)
		requireNoCompletionProgress(t, events)
		transport.assertDone()
	})

	t.Run("completion failure", func(t *testing.T) {
		// A rejected completion never emits terminal progress
		events := make([]UploadProgress, 0)
		client, transport := newMockClient(t,
			func(_ *http.Request) *http.Response {
				return mockResponse(http.StatusOK, `{"key":"key","uploadId":"upload"}`, nil)
			},
			func(_ *http.Request) *http.Response { return mockResponse(http.StatusOK, `{"etag":"etag-1"}`, nil) },
			func(req *http.Request) *http.Response {
				require.Equal(t, "complete", req.Header.Get("X-Mpu-Action"))
				return mockResponse(http.StatusServiceUnavailable, `{"error":{"code":"service_unavailable"}}`, nil)
			},
		)
		client.retries = 0
		result, err := client.PutStream(t.Context(), "data.bin", strings.NewReader("content"), &PutOptions{
			Multipart: true,
			OnUploadProgress: func(progress UploadProgress) {
				events = append(events, progress)
			},
		})

		require.ErrorIs(t, err, ErrServiceUnavailable)
		require.Equal(t, PutResult{}, result)
		requireNoCompletionProgress(t, events)
		transport.assertDone()
	})

	t.Run("source read failure", func(t *testing.T) {
		// A source error stops before any part request
		readErr := errors.New("source read failed")
		body := &partialErrorReader{data: []byte("partial"), err: readErr}
		client, transport := newMockClient(t, func(_ *http.Request) *http.Response {
			return mockResponse(http.StatusOK, `{"key":"key","uploadId":"upload"}`, nil)
		})
		_, err := client.PutStream(t.Context(), "data.bin", body, &PutOptions{Multipart: true})

		require.ErrorIs(t, err, readErr)
		transport.assertDone()
	})
}

func TestPutMultipartStopsBeforeReadingAfterCancellation(t *testing.T) {
	// Cancel as soon as the server allocates the multipart upload
	ctx, cancel := context.WithCancel(t.Context())
	body := &countingReader{reader: strings.NewReader("content")}
	client, transport := newMockClient(t, func(_ *http.Request) *http.Response {
		cancel()
		return mockResponse(http.StatusOK, `{"key":"key","uploadId":"upload"}`, nil)
	})

	// Cancellation is classified without consuming the first part
	_, err := client.PutStream(ctx, "data.bin", body, &PutOptions{Multipart: true})
	require.ErrorIs(t, err, ErrRequestAborted)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, body.bytesRead)
	transport.assertDone()
}

func TestPutMultipartAppliesIfMatchOnlyToLifecycleRequests(t *testing.T) {
	// Conditional replacement belongs on create and complete, never part transfer
	client, transport := newMockClient(t,
		func(req *http.Request) *http.Response {
			require.Equal(t, "etag", req.Header.Get("X-If-Match"))
			return mockResponse(http.StatusOK, `{"key":"key","uploadId":"upload"}`, nil)
		},
		func(req *http.Request) *http.Response {
			require.Empty(t, req.Header.Get("X-If-Match"))
			return mockResponse(http.StatusOK, `{"etag":"part-etag"}`, nil)
		},
		func(req *http.Request) *http.Response {
			require.Equal(t, "etag", req.Header.Get("X-If-Match"))
			return mockResponse(http.StatusOK, `{"pathname":"data.bin","etag":"complete"}`, nil)
		},
	)

	// Automatic multipart can complete a conditional overwrite without orphaning an upload
	result, err := client.PutStream(t.Context(), "data.bin", strings.NewReader("content"), &PutOptions{
		AllowOverwrite: OverwriteAllow,
		IfMatch:        "etag",
		Multipart:      true,
	})
	require.NoError(t, err)
	require.Equal(t, "complete", result.ETag)
	transport.assertDone()
}

func TestUploadPartStreamPreservesReaderFailure(t *testing.T) {
	// Return the source error from the transport while reading the request body
	readErr := errors.New("part read failed")
	events := make([]UploadProgress, 0)
	// #nosec G101 -- not a secret
	client, err := NewFromToken("vercel_blob_rw_storeid_secret", &ClientOptions{
		HTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			_, bodyErr := io.ReadAll(req.Body)
			return nil, fmt.Errorf("read request body: %w", bodyErr)
		})},
		APIURL: "https://api.example.test/blob",
	})
	require.NoError(t, err)
	body := &partialErrorReader{data: []byte("partial"), err: readErr}
	uploader, err := client.ResumeMultipartUploader("data.bin", MultipartUpload{Key: "key", UploadID: "upload"}, &MultipartOptions{
		OnUploadProgress: func(progress UploadProgress) {
			events = append(events, progress)
		},
	})
	require.NoError(t, err)
	_, err = uploader.UploadPartStream(t.Context(), 1, body)

	// Preserve the source cause and withhold successful completion progress
	require.ErrorIs(t, err, readErr)
	requireNoCompletionProgress(t, events)
}

func multipartSizes(totalSize int) []int {
	// Empty objects still require one multipart part
	if totalSize == 0 {
		return []int{0}
	}

	sizes := make([]int, 0, totalSize/multipartPartSize+1)
	remaining := totalSize
	for remaining > 0 {
		partSize := min(remaining, multipartPartSize)
		sizes = append(sizes, partSize)
		remaining -= partSize
	}

	return sizes
}

func requireNoCompletionProgress(t *testing.T, events []UploadProgress) {
	t.Helper()

	// Failure paths may report bytes read but never successful acceptance
	for _, event := range events {
		require.Less(t, event.Percentage, float64(100))
	}
}

func TestPutMultipartUsesBoundedUploadFlow(t *testing.T) {
	client, transport := newMockClient(t,
		func(_ *http.Request) *http.Response {
			return mockResponse(http.StatusOK, `{"key":"key","uploadId":"upload"}`, nil)
		},
		func(req *http.Request) *http.Response {
			require.Equal(t, "upload", req.Header.Get("X-Mpu-Action"))
			return mockResponse(http.StatusOK, `{"etag":"part-etag"}`, nil)
		},
		func(req *http.Request) *http.Response {
			require.Equal(t, "complete", req.Header.Get("X-Mpu-Action"))
			return mockResponse(http.StatusOK, `{"url":"https://storeid.public.blob.vercel-storage.com/small.bin","downloadUrl":"https://storeid.public.blob.vercel-storage.com/small.bin?download=1","pathname":"small.bin","contentType":"application/octet-stream","contentDisposition":"inline","etag":"done"}`, nil)
		},
	)

	result, err := client.PutStream(t.Context(), "small.bin", &oneByteReader{value: "small"}, &PutOptions{Multipart: true})
	require.NoError(t, err)
	require.Equal(t, "done", result.ETag)
	require.Equal(t, "https://storeid.public.blob.vercel-storage.com/small.bin", result.URL)
	require.Equal(t, "https://storeid.public.blob.vercel-storage.com/small.bin?download=1", result.DownloadURL)
	require.Equal(t, "small.bin", result.Pathname)
	require.Equal(t, "application/octet-stream", result.ContentType)
	require.Equal(t, "inline", result.ContentDisposition)
	transport.assertDone()
}
