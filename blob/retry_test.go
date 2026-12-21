package blob

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const serviceUnavailableBody = `{"error":{"code":"service_unavailable"}}`

func TestControlPlaneRequestsRetryTransientFailures(t *testing.T) {
	var requestIDs []string
	attempt := func(statusCode int, body string) func(*http.Request) *http.Response {
		return func(req *http.Request) *http.Response {
			require.Equal(t, strconv.Itoa(len(requestIDs)), req.Header.Get("X-Api-Blob-Request-Attempt"))
			requestIDs = append(requestIDs, req.Header.Get("X-Api-Blob-Request-Id"))
			return mockResponse(statusCode, body, nil)
		}
	}
	//nolint:bodyclose // The client under test consumes and closes each returned response
	client, transport := newMockClient(t,
		attempt(http.StatusServiceUnavailable, serviceUnavailableBody),
		attempt(http.StatusInternalServerError, `{"error":{"code":"internal_server_error"}}`),
		// No code means an unknown error
		attempt(http.StatusBadGateway, "bad gateway"),
		attempt(http.StatusOK, `{"pathname":"a.txt"}`),
	)

	head, err := client.Head(t.Context(), "a.txt", nil)
	require.NoError(t, err)
	require.Equal(t, "a.txt", head.Pathname)

	require.Len(t, slices.Compact(requestIDs), 1)
	require.NotEmpty(t, requestIDs[0])
	transport.assertDone()
}

func TestControlPlaneRequestsDoNotRetryOtherFailures(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		body       string
		errorText  string
	}{
		{name: "missing blob", statusCode: http.StatusNotFound, body: `{"error":{"code":"not_found"}}`, errorText: "not_found"},
		{name: "rate limit", statusCode: http.StatusTooManyRequests, body: `{"error":{"code":"rate_limited"}}`, errorText: "rate_limited"},
		{name: "malformed success", statusCode: http.StatusOK, body: "not-json", errorText: "error parsing response body"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client, transport := newMockClient(t, func(_ *http.Request) *http.Response {
				return mockResponse(test.statusCode, test.body, nil)
			})

			_, err := client.Head(t.Context(), "a.txt", nil)
			require.ErrorContains(t, err, test.errorText)
			transport.assertDone()
		})
	}
}

func TestUnreadableErrorBodiesPreserveRetryPolicy(t *testing.T) {
	t.Setenv(retriesEnvironment, "2")
	tests := []struct {
		statusCode int
		attempts   int
		target     error
	}{
		{statusCode: http.StatusUnauthorized, attempts: 1, target: ErrAccess},
		{statusCode: http.StatusForbidden, attempts: 1, target: ErrAccess},
		{statusCode: http.StatusNotFound, attempts: 1, target: ErrNotFound},
		{statusCode: http.StatusPreconditionFailed, attempts: 1, target: ErrPreconditionFailed},
		{statusCode: http.StatusTooManyRequests, attempts: 1, target: ErrRateLimited},
		{statusCode: http.StatusServiceUnavailable, attempts: 3, target: ErrServiceUnavailable},
		{statusCode: http.StatusBadGateway, attempts: 3, target: ErrUnknown},
	}

	for _, test := range tests {
		t.Run(http.StatusText(test.statusCode), func(t *testing.T) {
			for _, data := range []string{"", `{"error":`} {
				t.Run(strconv.Quote(data), func(t *testing.T) {
					var bodies []*trackingReadCloser
					handlers := make([]func(*http.Request) *http.Response, test.attempts)
					for i := range handlers {
						handlers[i] = func(_ *http.Request) *http.Response {
							body := &trackingReadCloser{reader: &partialErrorReader{data: []byte(data), err: io.ErrUnexpectedEOF}}
							bodies = append(bodies, body)
							res := responseWithBody(test.statusCode, body)
							res.Header.Set("Retry-After", "60")
							return res
						}
					}
					client, transport := newMockClient(t, handlers...)

					_, err := client.Head(t.Context(), "a.txt", nil)
					require.ErrorIs(t, err, io.ErrUnexpectedEOF)
					require.ErrorIs(t, err, test.target)
					var apiErr *APIError
					require.ErrorAs(t, err, &apiErr)
					require.Equal(t, test.statusCode, apiErr.StatusCode)
					require.Equal(t, time.Minute, apiErr.RetryAfter)
					if test.statusCode == http.StatusTooManyRequests {
						var rateLimitedErr *RateLimitedError
						require.ErrorAs(t, err, &rateLimitedErr)
					}
					transport.assertDone()
					for _, body := range bodies {
						require.Equal(t, 1, body.closeCalls)
					}
				})
			}
		})
	}
}

func TestRetriesStopAtTheConfiguredCount(t *testing.T) {
	unavailable := func(_ *http.Request) *http.Response {
		return mockResponse(http.StatusServiceUnavailable, serviceUnavailableBody, nil)
	}
	client, transport := newMockClient(t, unavailable, unavailable, unavailable)
	client.retries = 2

	_, err := client.Head(t.Context(), "a.txt", nil)
	require.ErrorIs(t, err, ErrServiceUnavailable)
	transport.assertDone()
}

func TestRetriesComeFromVercelBlobRetries(t *testing.T) {
	tests := []struct {
		value   string
		retries int
	}{
		{value: "", retries: defaultRetries},
		{value: "0", retries: 0},
		{value: "3", retries: 3},
		{value: " 4 ", retries: 4},
		{value: "-1", retries: defaultRetries},
		{value: "many", retries: defaultRetries},
	}

	for _, test := range tests {
		t.Run(strconv.Quote(test.value), func(t *testing.T) {
			t.Setenv(retriesEnvironment, test.value)
			client, _ := newMockClient(t)
			require.Equal(t, test.retries, client.retries)
		})
	}
}

func TestTransportFailuresAreRetried(t *testing.T) {
	calls := 0
	client, err := NewFromToken("vercel_blob_rw_storeid_secret", &ClientOptions{
		HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				return nil, errors.New("connection reset")
			}

			return mockResponse(http.StatusOK, `{"pathname":"a.txt"}`, nil), nil
		})},
		APIURL: "https://api.example.test/blob",
	})
	require.NoError(t, err)
	client.retryBaseDelay = 0

	_, err = client.Head(t.Context(), "a.txt", nil)
	require.NoError(t, err)
	require.Equal(t, 2, calls)
}

func TestInMemoryBodiesAreSentAgainOnRetry(t *testing.T) {
	t.Run("put", func(t *testing.T) {
		var bodies []string
		var events []UploadProgress
		client, transport := newMockClient(t,
			func(req *http.Request) *http.Response {
				bodies = append(bodies, readRequestBody(t, req))
				return mockResponse(http.StatusServiceUnavailable, serviceUnavailableBody, nil)
			},
			func(req *http.Request) *http.Response {
				require.Equal(t, int64(len("content")), req.ContentLength)
				bodies = append(bodies, readRequestBody(t, req))
				return mockResponse(http.StatusOK, `{"pathname":"a.txt"}`, nil)
			},
		)

		_, err := client.Put(t.Context(), "a.txt", []byte("content"), &PutOptions{
			OnUploadProgress: func(progress UploadProgress) {
				events = append(events, progress)
			},
		})
		require.NoError(t, err)
		require.Equal(t, []string{"content", "content"}, bodies)

		// The failed attempt's bytes are not counted twice
		for _, event := range events {
			require.LessOrEqual(t, event.Loaded, int64(len("content")))
		}
		require.Equal(t, UploadProgress{Loaded: 7, Total: 7, Percentage: 100}, events[len(events)-1])
		transport.assertDone()
	})

	t.Run("multipart part and completion", func(t *testing.T) {
		var parts, completions []string
		client, transport := newMockClient(t,
			func(_ *http.Request) *http.Response {
				return mockResponse(http.StatusOK, `{"key":"key","uploadId":"upload"}`, nil)
			},
			func(req *http.Request) *http.Response {
				parts = append(parts, readRequestBody(t, req))
				return mockResponse(http.StatusServiceUnavailable, serviceUnavailableBody, nil)
			},
			func(req *http.Request) *http.Response {
				parts = append(parts, readRequestBody(t, req))
				return mockResponse(http.StatusOK, `{"etag":"etag-1"}`, nil)
			},
			func(req *http.Request) *http.Response {
				completions = append(completions, readRequestBody(t, req))
				return mockResponse(http.StatusServiceUnavailable, serviceUnavailableBody, nil)
			},
			func(req *http.Request) *http.Response {
				completions = append(completions, readRequestBody(t, req))
				return mockResponse(http.StatusOK, `{"pathname":"data.bin"}`, nil)
			},
		)

		// Multipart buffers each part, so a part is retried even from a stream
		_, err := client.PutStream(t.Context(), "data.bin", strings.NewReader("content"), &PutOptions{Multipart: true})
		require.NoError(t, err)
		require.Equal(t, []string{"content", "content"}, parts)
		require.Equal(t, []string{`[{"partNumber":1,"etag":"etag-1"}]`, `[{"partNumber":1,"etag":"etag-1"}]`}, completions)
		transport.assertDone()
	})
}

func TestMultipartPartsDoNotShareABuffer(t *testing.T) {
	firstPart := bytes.Repeat([]byte("a"), multipartPartSize)
	var abandoned io.Reader
	client, transport := newMockClient(t,
		func(_ *http.Request) *http.Response {
			return mockResponse(http.StatusOK, `{"key":"key","uploadId":"upload"}`, nil)
		},
		func(req *http.Request) *http.Response {
			// A transport may answer first and read the body later
			abandoned = req.Body
			return mockResponse(http.StatusServiceUnavailable, serviceUnavailableBody, nil)
		},
		func(req *http.Request) *http.Response {
			readRequestBody(t, req)
			return mockResponse(http.StatusOK, `{"etag":"etag-1"}`, nil)
		},
		func(req *http.Request) *http.Response {
			require.Equal(t, "b", readRequestBody(t, req))
			return mockResponse(http.StatusOK, `{"etag":"etag-2"}`, nil)
		},
		func(_ *http.Request) *http.Response {
			late, err := io.ReadAll(abandoned)
			require.NoError(t, err)
			require.True(t, bytes.Equal(firstPart, late), "the next part overwrote the body of an abandoned attempt")
			return mockResponse(http.StatusOK, `{"pathname":"data.bin"}`, nil)
		},
	)

	source := bytes.NewReader(append(slices.Clone(firstPart), 'b'))
	_, err := client.PutStream(t.Context(), "data.bin", source, &PutOptions{Multipart: true})
	require.NoError(t, err)
	transport.assertDone()
}

func TestStreamsAreNotRetried(t *testing.T) {
	tests := []struct {
		name string
		call func(*testing.T, *Client) error
	}{
		{
			name: "put stream",
			call: func(t *testing.T, client *Client) error {
				t.Helper()
				_, err := client.PutStream(t.Context(), "a.txt", strings.NewReader("content"), nil)
				return err
			},
		},
		{
			name: "part stream",
			call: func(t *testing.T, client *Client) error {
				t.Helper()
				uploader, err := client.ResumeMultipartUploader("a.txt", MultipartUpload{UploadID: "upload", Key: "key"}, nil)
				require.NoError(t, err)
				_, err = uploader.UploadPartStream(t.Context(), 1, strings.NewReader("content"))
				return err
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client, transport := newMockClient(t, func(req *http.Request) *http.Response {
				readRequestBody(t, req)
				return mockResponse(http.StatusServiceUnavailable, serviceUnavailableBody, nil)
			})

			err := test.call(t, client)
			require.ErrorIs(t, err, ErrServiceUnavailable)
			transport.assertDone()
		})
	}
}

func TestRetryWaitEndsWithTheContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	client, transport := newMockClient(t, func(_ *http.Request) *http.Response {
		cancel()
		return mockResponse(http.StatusServiceUnavailable, serviceUnavailableBody, nil)
	})
	client.retryBaseDelay = time.Hour

	_, err := client.Head(ctx, "a.txt", nil)
	require.ErrorIs(t, err, ErrRequestAborted)
	require.ErrorIs(t, err, context.Canceled)
	transport.assertDone()
}

func TestRetryBackoffDoublesUpToTheCap(t *testing.T) {
	client := &Client{retryBaseDelay: defaultRetryBaseDelay}
	tests := []struct {
		retry int
		delay time.Duration
	}{
		{retry: 1, delay: 100 * time.Millisecond},
		{retry: 2, delay: 200 * time.Millisecond},
		{retry: 5, delay: 1600 * time.Millisecond},
		{retry: 6, delay: 2 * time.Second},
		{retry: 1000, delay: 2 * time.Second},
	}

	for _, test := range tests {
		for range 100 {
			wait := client.retryBackoff(test.retry)
			require.GreaterOrEqual(t, wait, test.delay, "retry %d", test.retry)
			require.LessOrEqual(t, wait, 2*test.delay, "retry %d", test.retry)
		}
	}
}

func readRequestBody(t *testing.T, req *http.Request) string {
	t.Helper()

	body, err := io.ReadAll(req.Body)
	require.NoError(t, err)

	return string(body)
}
