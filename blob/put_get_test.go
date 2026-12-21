package blob

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type oneByteReader struct {
	value string
	index int
}

func (r *oneByteReader) Read(buffer []byte) (int, error) {
	if r.index >= len(r.value) {
		return 0, io.EOF
	}

	buffer[0] = r.value[r.index]
	r.index++
	return 1, nil
}

func TestPutAndPutStream(t *testing.T) {
	handler := func(expectedBody string) func(*http.Request) *http.Response {
		return func(req *http.Request) *http.Response {
			require.Equal(t, http.MethodPut, req.Method)
			require.Equal(t, "images/hello world.txt", req.URL.Query().Get("pathname"))
			require.Equal(t, "Bearer vercel_blob_rw_storeid_secret", req.Header.Get("Authorization"))
			require.Equal(t, "12", req.Header.Get("X-Api-Version"))
			require.Equal(t, "public", req.Header.Get("X-Vercel-Blob-Access"))
			require.Equal(t, "text/plain", req.Header.Get("X-Content-Type"))
			require.Equal(t, "60", req.Header.Get("X-Cache-Control-Max-Age"))
			require.Equal(t, "1", req.Header.Get("X-Add-Random-Suffix"))
			require.Equal(t, "1", req.Header.Get("X-Allow-Overwrite"))
			require.Equal(t, `"old-etag"`, req.Header.Get("X-If-Match"))
			body, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			require.Equal(t, expectedBody, string(body))
			return mockResponse(http.StatusOK, `{"url":"https://storeid.public.blob.vercel-storage.com/images/hello.txt","downloadUrl":"https://storeid.public.blob.vercel-storage.com/images/hello.txt?download=1","pathname":"images/hello.txt","contentType":"text/plain","contentDisposition":"inline","etag":"new-etag"}`, nil)
		}
	}
	//nolint:bodyclose // The client under test consumes and closes both mock responses
	client, transport := newMockClient(t, handler("buffered"), handler("streamed"))
	progressEvents := make([]UploadProgress, 0)
	options := &PutOptions{
		ContentType:        "text/plain",
		CacheControlMaxAge: time.Minute,
		AddRandomSuffix:    RandomSuffixEnabled,
		AllowOverwrite:     OverwriteAllow,
		IfMatch:            `"old-etag"`,
		OnUploadProgress: func(progress UploadProgress) {
			progressEvents = append(progressEvents, progress)
		},
	}

	result, err := client.Put(t.Context(), "images/hello world.txt", []byte("buffered"), options)
	require.NoError(t, err)
	require.Equal(t, "new-etag", result.ETag)

	result, err = client.PutStream(t.Context(), "images/hello world.txt", &oneByteReader{value: "streamed"}, options)
	require.NoError(t, err)
	require.Equal(t, "images/hello.txt", result.Pathname)
	require.GreaterOrEqual(t, len(progressEvents), 6)
	require.Zero(t, progressEvents[0].Percentage)
	require.InDelta(t, 100, progressEvents[len(progressEvents)-1].Percentage, 0.001)
	transport.assertDone()
}

func TestPutSendsOptionalHeadersOnlyWhenTheCallerDecided(t *testing.T) {
	tests := []struct {
		name               string
		options            *PutOptions
		addRandomSuffix    string
		allowOverwrite     string
		cacheControlMaxAge string
	}{
		// A nil pointer and the zero struct both stand for every default, so neither sends an optional header
		{name: "nil options"},
		{name: "zero options", options: &PutOptions{}},
		{
			name:            "explicitly disabled",
			options:         &PutOptions{AddRandomSuffix: RandomSuffixDisabled, AllowOverwrite: OverwriteDeny},
			addRandomSuffix: "0",
			allowOverwrite:  "0",
		},
		{
			name:            "explicitly enabled",
			options:         &PutOptions{AddRandomSuffix: RandomSuffixEnabled, AllowOverwrite: OverwriteAllow},
			addRandomSuffix: "1",
			allowOverwrite:  "1",
		},
		{
			// The wire format carries whole seconds, so a finer max age is truncated rather than rounded
			name:               "max age in whole seconds",
			options:            &PutOptions{CacheControlMaxAge: time.Minute + 1500*time.Millisecond},
			cacheControlMaxAge: "61",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// A field the caller left at its zero value leaves the default to the service, which only an absent header does
			client, transport := newMockClient(t, func(req *http.Request) *http.Response {
				require.Equal(t, test.addRandomSuffix, req.Header.Get("X-Add-Random-Suffix"))
				require.Equal(t, test.allowOverwrite, req.Header.Get("X-Allow-Overwrite"))
				require.Equal(t, test.cacheControlMaxAge, req.Header.Get("X-Cache-Control-Max-Age"))
				require.Empty(t, req.Header.Get("X-Content-Type"))
				require.Empty(t, req.Header.Get("X-If-Match"))
				return mockResponse(http.StatusOK, `{"pathname":"a.txt"}`, nil)
			})

			_, err := client.Put(t.Context(), "a.txt", []byte("content"), test.options)
			require.NoError(t, err)
			transport.assertDone()
		})
	}
}

func TestGetAndGetStream(t *testing.T) {
	lastModified := time.Date(2026, time.September, 10, 12, 30, 0, 0, time.UTC)
	handler := func(expectedCache string, body string) func(*http.Request) *http.Response {
		return func(req *http.Request) *http.Response {
			require.Equal(t, http.MethodGet, req.Method)
			require.Equal(t, "storeid.private.blob.vercel-storage.com", req.URL.Host)
			require.Equal(t, "/images/a.txt", req.URL.Path)
			require.Equal(t, expectedCache, req.URL.Query().Get("cache"))
			require.Equal(t, `"etag-1"`, req.Header.Get("If-None-Match"))
			headers := make(http.Header)
			headers.Set("Content-Type", "text/plain")
			headers.Set("Content-Length", "7")
			headers.Set("Cache-Control", "public, max-age=60")
			headers.Set("Last-Modified", lastModified.Format(http.TimeFormat))
			headers.Set("ETag", `"etag-2"`)
			return mockResponse(http.StatusOK, body, headers)
		}
	}

	// The store class comes from the client, so a private store is addressed on its own object domain
	//nolint:bodyclose // The test closes the streaming response and Get closes the buffered response
	client, transport := newMockClientWithAccess(t, AccessPrivate, handler("", "content"), handler("0", "content"))

	stream, err := client.GetStream(t.Context(), "images/a.txt", &GetOptions{IfNoneMatch: `"etag-1"`})
	require.NoError(t, err)
	data, err := io.ReadAll(stream.Body)
	require.NoError(t, err)
	err = stream.Body.Close()
	require.NoError(t, err)
	require.Equal(t, "content", string(data))
	require.Equal(t, int64(7), stream.Size)
	require.Equal(t, lastModified, stream.UploadedAt)
	require.Equal(t, "public, max-age=60", stream.CacheControl)
	require.Equal(t, "https://storeid.private.blob.vercel-storage.com/images/a.txt?download=1", stream.DownloadURL)
	require.Equal(t, "text/plain", stream.Headers.Get("Content-Type"))

	downloaded, err := client.Get(t.Context(), "images/a.txt", &GetOptions{IfNoneMatch: `"etag-1"`, SkipCache: true})
	require.NoError(t, err)
	require.Equal(t, "content", string(downloaded.Data))
	require.Equal(t, int64(7), downloaded.Size)
	require.Equal(t, `"etag-2"`, downloaded.ETag)
	require.Equal(t, lastModified, downloaded.UploadedAt)
	require.Equal(t, "public, max-age=60", downloaded.CacheControl)
	transport.assertDone()
}

func TestGetReportsMissingAndUnmodifiedBlobsAsErrors(t *testing.T) {
	client, transport := newMockClient(t,
		func(_ *http.Request) *http.Response {
			return mockResponse(http.StatusNotFound, `{"error":{"code":"not_found"}}`, nil)
		},
		func(_ *http.Request) *http.Response {
			headers := make(http.Header)
			headers.Set("ETag", `"same"`)
			return mockResponse(http.StatusNotModified, "", headers)
		},
	)

	// A missing blob names the target it was looked up by instead of returning an empty result
	downloaded, err := client.Get(t.Context(), "missing.txt", nil)
	require.Nil(t, downloaded.Data)
	var notFoundErr *NotFoundError
	require.ErrorAs(t, err, &notFoundErr)
	require.Equal(t, "missing.txt", notFoundErr.URLOrPathname)
	require.ErrorIs(t, err, ErrNotFound)
	require.Empty(t, downloaded.ETag)

	// A conditional hit carries no body, but still reports the ETag the caller matched against
	stream, err := client.GetStream(t.Context(), "cached.txt", &GetOptions{IfNoneMatch: `"same"`})
	require.ErrorIs(t, err, ErrNotModified)
	require.Nil(t, stream.Body)
	require.Equal(t, `"same"`, stream.ETag)
	require.Zero(t, stream.Size)
	transport.assertDone()
}

func TestGetAndGetStreamAcceptPartialContent(t *testing.T) {
	// A Range header asks for part of the object, so the 206 that answers it is a success as in @vercel/blob
	handler := func(req *http.Request) *http.Response {
		require.Equal(t, "bytes=0-3", req.Header.Get("Range"))
		headers := http.Header{
			"Content-Length": []string{"4"},
			"Content-Range":  []string{"bytes 0-3/7"},
		}
		return mockResponse(http.StatusPartialContent, "cont", headers)
	}
	client, transport := newMockClient(t, handler, handler)
	options := &GetOptions{Headers: http.Header{"Range": []string{"bytes=0-3"}}}

	downloaded, err := client.Get(t.Context(), "a.txt", options)
	require.NoError(t, err)
	require.Equal(t, "cont", string(downloaded.Data))
	require.Equal(t, int64(4), downloaded.Size, "a ranged download reports the length of the range")
	require.Equal(t, "bytes 0-3/7", downloaded.Headers.Get("Content-Range"))

	stream, err := client.GetStream(t.Context(), "a.txt", options)
	require.NoError(t, err)
	data, err := io.ReadAll(stream.Body)
	closeErr := stream.Body.Close()
	require.NoError(t, err)
	require.NoError(t, closeErr)
	require.Equal(t, "cont", string(data))
	transport.assertDone()
}

func TestGetReportsTheMatchedValidatorWhenA304OmitsIt(t *testing.T) {
	// Vercel Blob answers a revalidation without repeating the ETag, and the caller still needs one to revalidate with next time
	client, transport := newMockClient(t, func(req *http.Request) *http.Response {
		require.Equal(t, `"current"`, req.Header.Get("If-None-Match"))

		return mockResponse(http.StatusNotModified, "", nil)
	})

	downloaded, err := client.Get(t.Context(), "cached.txt", &GetOptions{IfNoneMatch: `"current"`})
	require.ErrorIs(t, err, ErrNotModified)
	require.Equal(t, `"current"`, downloaded.ETag, "a 304 is the service confirming the validator the caller sent")
	require.Zero(t, downloaded.Size)
	require.WithinDuration(t, time.Now(), downloaded.UploadedAt, time.Minute)
	require.Empty(t, downloaded.ContentType)
	require.Empty(t, downloaded.Headers.Get("ETag"), "the reported headers stay a faithful copy of the response")
	transport.assertDone()
}

func TestGetConfirmsOnlyASingleValidatorWhenA304OmitsIt(t *testing.T) {
	tests := []struct {
		name        string
		ifNoneMatch string
		etag        string
	}{
		{name: "strong", ifNoneMatch: `"current"`, etag: `"current"`},
		{name: "weak", ifNoneMatch: ` W/"current" `, etag: `W/"current"`},
		{name: "comma inside the tag", ifNoneMatch: `"a,b"`, etag: `"a,b"`},
		{name: "list", ifNoneMatch: `"a", "b"`},
		{name: "any", ifNoneMatch: "*"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client, transport := newMockClient(t, func(*http.Request) *http.Response {
				return mockResponse(http.StatusNotModified, "", nil)
			})

			stream, err := client.GetStream(t.Context(), "cached.txt", &GetOptions{IfNoneMatch: test.ifNoneMatch})
			require.ErrorIs(t, err, ErrNotModified)
			require.Equal(t, test.etag, stream.ETag)
			transport.assertDone()
		})
	}
}

func TestDownloadResultsJSONOmitsContent(t *testing.T) {
	metadata := DownloadMetadata{Blob: Blob{URL: "https://store.public.blob.vercel-storage.com/a.txt"}}
	tests := []struct {
		name   string
		result any
	}{
		{name: "buffered", result: GetResult{DownloadMetadata: metadata, Data: []byte("content")}},
		{name: "streamed", result: GetStreamResult{DownloadMetadata: metadata, Body: io.NopCloser(strings.NewReader("content"))}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			encoded, err := json.Marshal(test.result)
			require.NoError(t, err)

			var fields map[string]any
			require.NoError(t, json.Unmarshal(encoded, &fields))
			require.ElementsMatch(t, []string{
				"url", "downloadUrl", "pathname", "etag",
				"size", "contentType", "contentDisposition", "cacheControl", "uploadedAt", "headers",
			}, slices.Collect(maps.Keys(fields)))
		})
	}
}

func TestDownloadURL(t *testing.T) {
	result, err := DownloadURL("https://store.public.blob.vercel-storage.com/a.txt?x=1")
	require.NoError(t, err)
	require.Contains(t, result, "download=1")
	require.Contains(t, result, "x=1")
}

func TestWriteValidationAvoidsRequestsAndBodyReads(t *testing.T) {
	tests := []struct {
		name      string
		call      func(*Client, io.Reader) error
		parameter string
		errorText string
	}{
		{
			name: "empty pathname",
			call: func(client *Client, body io.Reader) error {
				_, err := client.PutStream(t.Context(), "", body, nil)
				return err
			},
			parameter: "pathname",
			errorText: "pathname is required",
		},
		{
			name: "long pathname",
			call: func(client *Client, body io.Reader) error {
				_, err := client.PutStream(t.Context(), strings.Repeat("a", maximumPathnameLength+1), body, nil)
				return err
			},
			parameter: "pathname",
			errorText: "pathname is too long",
		},
		{
			name: "double slash",
			call: func(client *Client, body io.Reader) error {
				_, err := client.PutStream(t.Context(), "a//b", body, nil)
				return err
			},
			parameter: "pathname",
			errorText: `pathname cannot contain "//"`,
		},
		{
			name: "dot segment",
			call: func(client *Client, body io.Reader) error {
				_, err := client.PutStream(t.Context(), "dir/../a.txt", body, nil)
				return err
			},
			parameter: "pathname",
			errorText: `pathname cannot contain "." or ".." segments`,
		},
		{
			name: "control character",
			call: func(client *Client, body io.Reader) error {
				_, err := client.PutStream(t.Context(), "line\nbreak.txt", body, nil)
				return err
			},
			parameter: "pathname",
			errorText: "pathname cannot contain control characters",
		},
		{
			name: "dotted copy source",
			call: func(client *Client, _ io.Reader) error {
				_, err := client.Copy(t.Context(), "https://storeid.public.blob.vercel-storage.com/dir/../source.txt", "a.txt", nil)
				return err
			},
			parameter: "fromURL",
			errorText: `"." or ".." segments`,
		},
		{
			name: "negative cache age",
			call: func(client *Client, body io.Reader) error {
				_, err := client.PutStream(t.Context(), "a.txt", body, &PutOptions{CacheControlMaxAge: -time.Minute})
				return err
			},
			parameter: "PutOptions.CacheControlMaxAge",
			errorText: "CacheControlMaxAge must be zero or at least one minute",
		},
		{
			// The service rejects a max age under one minute, so the client refuses it before sending the body
			name: "cache age under a minute",
			call: func(client *Client, body io.Reader) error {
				_, err := client.PutStream(t.Context(), "a.txt", body, &PutOptions{CacheControlMaxAge: 59 * time.Second})
				return err
			},
			parameter: "PutOptions.CacheControlMaxAge",
			errorText: "CacheControlMaxAge must be zero or at least one minute",
		},
		{
			name: "copy cache age under a minute",
			call: func(client *Client, _ io.Reader) error {
				_, err := client.Copy(t.Context(), "https://storeid.public.blob.vercel-storage.com/source.txt", "a.txt", &CopyOptions{CacheControlMaxAge: time.Second})
				return err
			},
			parameter: "CopyOptions.CacheControlMaxAge",
			errorText: "CacheControlMaxAge must be zero or at least one minute",
		},
		{
			// An undeclared value would otherwise send no header and silently fall back to the service default
			name: "undeclared overwrite value",
			call: func(client *Client, body io.Reader) error {
				_, err := client.PutStream(t.Context(), "a.txt", body, &PutOptions{AllowOverwrite: Overwrite(9)})
				return err
			},
			parameter: "PutOptions.AllowOverwrite",
			errorText: "AllowOverwrite must be OverwriteDefault, OverwriteAllow, or OverwriteDeny",
		},
		{
			name: "undeclared random suffix value",
			call: func(client *Client, body io.Reader) error {
				_, err := client.PutStream(t.Context(), "a.txt", body, &PutOptions{AddRandomSuffix: RandomSuffix(-1)})
				return err
			},
			parameter: "PutOptions.AddRandomSuffix",
			errorText: "AddRandomSuffix must be RandomSuffixDefault, RandomSuffixEnabled, or RandomSuffixDisabled",
		},
		{
			name: "copy undeclared random suffix value",
			call: func(client *Client, _ io.Reader) error {
				_, err := client.Copy(t.Context(), "https://storeid.public.blob.vercel-storage.com/source.txt", "a.txt", &CopyOptions{AddRandomSuffix: RandomSuffix(3)})
				return err
			},
			parameter: "CopyOptions.AddRandomSuffix",
			errorText: "AddRandomSuffix must be",
		},
		{
			name: "IfMatch without overwrite",
			call: func(client *Client, body io.Reader) error {
				_, err := client.PutStream(t.Context(), "a.txt", body, &PutOptions{IfMatch: "etag"})
				return err
			},
			parameter: "PutOptions.IfMatch",
			errorText: "IfMatch requires AllowOverwrite set to OverwriteAllow",
		},
		{
			name: "IfMatch with overwrite refused",
			call: func(client *Client, body io.Reader) error {
				_, err := client.PutStream(t.Context(), "a.txt", body, &PutOptions{IfMatch: "etag", AllowOverwrite: OverwriteDeny})
				return err
			},
			parameter: "PutOptions.IfMatch",
			errorText: "IfMatch requires AllowOverwrite set to OverwriteAllow",
		},
		{
			name: "nil stream",
			call: func(client *Client, _ io.Reader) error {
				_, err := client.PutStream(t.Context(), "a.txt", nil, nil)
				return err
			},
			parameter: "body",
			errorText: "body is required",
		},
		{
			name: "empty copy source",
			call: func(client *Client, _ io.Reader) error {
				_, err := client.Copy(t.Context(), "", "a.txt", nil)
				return err
			},
			parameter: "fromURL",
			errorText: "source URL is required",
		},
		{
			name: "empty folder pathname",
			call: func(client *Client, _ io.Reader) error {
				_, err := client.CreateFolder(t.Context(), "", nil)
				return err
			},
			parameter: "pathname",
			errorText: "pathname is required",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// Reject invalid writes without consuming caller-owned streams
			client, transport := newMockClient(t)
			body := &countingReader{reader: strings.NewReader("content")}
			err := test.call(client, body)

			require.ErrorContains(t, err, test.errorText)
			require.ErrorIs(t, err, ErrInvalidInput)
			require.Zero(t, body.readCalls)
			require.Zero(t, body.bytesRead)

			// Every rejected input names the options field or argument at fault
			var validationErr *ValidationError
			require.ErrorAs(t, err, &validationErr)
			require.Equal(t, test.parameter, validationErr.Parameter)
			transport.assertDone()
		})
	}
}

func TestCopyAcceptsIfMatchWithoutRequestingOverwrite(t *testing.T) {
	// The service replaces a copy destination regardless, so a conditional copy needs no overwrite permission
	client, transport := newMockClient(t, func(req *http.Request) *http.Response {
		require.Equal(t, `"etag-1"`, req.Header.Get("X-If-Match"))
		require.Empty(t, req.Header.Get("X-Allow-Overwrite"))
		return mockResponse(http.StatusOK, `{"pathname":"copy.txt"}`, nil)
	})

	result, err := client.Copy(t.Context(), "https://storeid.public.blob.vercel-storage.com/source.txt", "copy.txt", &CopyOptions{IfMatch: `"etag-1"`})
	require.NoError(t, err)
	require.Equal(t, "copy.txt", result.Pathname)
	transport.assertDone()
}

func TestProgressReaderCompletesOnlyAfterAcceptance(t *testing.T) {
	tests := []struct {
		name          string
		total         int64
		expectedTotal int64
	}{
		{name: "known length", total: 3, expectedTotal: 3},
		{name: "unknown length", total: -1, expectedTotal: 0},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// Consume the source while recording every callback before acceptance
			events := make([]UploadProgress, 0)
			reader := newProgressReader(&oneByteReader{value: "abc"}, test.total, func(progress UploadProgress) {
				events = append(events, progress)
			})
			_, err := io.ReadAll(reader)
			require.NoError(t, err)
			require.NotEmpty(t, events)

			// Intermediate progress remains monotonic and cannot claim completion
			previousLoaded := int64(-1)
			for _, event := range events {
				require.Greater(t, event.Loaded, previousLoaded)
				require.Equal(t, test.expectedTotal, event.Total)
				require.Less(t, event.Percentage, float64(100))
				previousLoaded = event.Loaded
			}

			// Acceptance emits exactly one terminal event
			reader.complete()
			require.InDelta(t, 100, events[len(events)-1].Percentage, 0.001)
			require.Equal(t, int64(3), events[len(events)-1].Loaded)
			require.Equal(t, int64(3), events[len(events)-1].Total)
			completionEvents := 0
			for _, event := range events {
				if event.Percentage == 100 {
					completionEvents++
				}
			}
			require.Equal(t, 1, completionEvents)
		})
	}
}

func TestUploadFailureDoesNotEmitCompletionProgress(t *testing.T) {
	// Consume an unknown-length stream before returning a service failure
	events := make([]UploadProgress, 0)
	client, transport := newMockClient(t, func(req *http.Request) *http.Response {
		_, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		return mockResponse(http.StatusServiceUnavailable, `{"error":{"code":"service_unavailable"}}`, nil)
	})
	result, err := client.PutStream(t.Context(), "failed.txt", &oneByteReader{value: "content"}, &PutOptions{OnUploadProgress: func(progress UploadProgress) {
		events = append(events, progress)
	}})
	require.ErrorIs(t, err, ErrServiceUnavailable)
	require.Equal(t, PutResult{}, result)

	// No failed upload may appear accepted to the caller
	require.NotEmpty(t, events)
	for _, event := range events {
		require.Less(t, event.Percentage, float64(100))
	}
	transport.assertDone()
}

func TestPutStreamPreservesReaderFailure(t *testing.T) {
	// Read the request body inside the transport so the source failure remains observable
	readErr := errors.New("upload read failed")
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

	// Preserve the source cause and withhold successful completion progress
	_, err = client.PutStream(t.Context(), "failed.txt", body, &PutOptions{OnUploadProgress: func(progress UploadProgress) {
		events = append(events, progress)
	}})
	require.ErrorIs(t, err, readErr)
	requireNoCompletionProgress(t, events)
}

func TestPutAndPutStreamReportRequestLengths(t *testing.T) {
	tests := []struct {
		name          string
		body          string
		stream        bool
		contentLength int64
	}{
		{name: "buffered", body: "12345678", contentLength: 8},
		{name: "streamed", body: "streamed", stream: true},
		{name: "empty buffered"},
		{name: "empty streamed", stream: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			streamBody := &countingReader{reader: strings.NewReader(test.body)}
			client, transport := newMockClient(t, func(req *http.Request) *http.Response {
				require.Equal(t, test.contentLength, req.ContentLength)
				require.Zero(t, streamBody.readCalls, "streams must not be read before transport")
				data, err := io.ReadAll(req.Body)
				require.NoError(t, err)
				require.Equal(t, test.body, string(data))
				return mockResponse(http.StatusOK, `{"pathname":"a.txt"}`, nil)
			})

			var err error
			if test.stream {
				_, err = client.PutStream(t.Context(), "a.txt", streamBody, nil)
				require.Positive(t, streamBody.readCalls)
			} else {
				_, err = client.Put(t.Context(), "a.txt", []byte(test.body), nil)
			}
			require.NoError(t, err)
			transport.assertDone()
		})
	}
}

func TestPutStreamAllowsAsynchronousTransportReads(t *testing.T) {
	bodyResult := make(chan error, 1)
	client, transport := newMockClient(t, func(req *http.Request) *http.Response {
		// RoundTripper can return a response before finishing the request body
		go func() {
			_, readErr := io.Copy(io.Discard, req.Body)
			closeErr := req.Body.Close()
			bodyResult <- errors.Join(readErr, closeErr)
		}()
		return mockResponse(http.StatusOK, `{"pathname":"a.txt"}`, nil)
	})
	body := strings.Repeat("content", 4096)

	_, err := client.PutStream(t.Context(), "a.txt", strings.NewReader(body), nil)
	require.NoError(t, <-bodyResult)
	require.NoError(t, err)
	transport.assertDone()
}

func TestUploadProgressEndsAtCompletionWhenTheTransportReadsLate(t *testing.T) {
	tests := []struct {
		name     string
		response string
		upload   func(ctx context.Context, client *Client, body io.Reader, onProgress func(UploadProgress)) error
	}{
		{
			name:     "PutStream",
			response: `{"pathname":"a.txt"}`,
			upload: func(ctx context.Context, client *Client, body io.Reader, onProgress func(UploadProgress)) error {
				_, err := client.PutStream(ctx, "a.txt", body, &PutOptions{OnUploadProgress: onProgress})
				return err
			},
		},
		{
			name:     "UploadPartStream",
			response: `{"etag":"part"}`,
			upload: func(ctx context.Context, client *Client, body io.Reader, onProgress func(UploadProgress)) error {
				uploader, err := client.ResumeMultipartUploader("a.bin", MultipartUpload{Key: "key", UploadID: "upload"}, &MultipartOptions{OnUploadProgress: onProgress})
				if err != nil {
					return err
				}
				_, err = uploader.UploadPartStream(ctx, 1, body)
				return err
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// The transport answers first and reads the body only after the upload reported 100 percent
			accepted := make(chan struct{})
			bodyResult := make(chan error, 1)
			client, transport := newMockClient(t, func(req *http.Request) *http.Response {
				go func() {
					<-accepted
					_, readErr := io.Copy(io.Discard, req.Body)
					bodyResult <- errors.Join(readErr, req.Body.Close())
				}()
				return mockResponse(http.StatusOK, test.response, nil)
			})

			// Recording without a lock lets the race detector prove the callbacks never overlap
			var events []UploadProgress
			onProgress := func(progress UploadProgress) {
				events = append(events, progress)
				if progress.Percentage == 100 {
					close(accepted)
				}
			}

			err := test.upload(t.Context(), client, strings.NewReader(strings.Repeat("content", 8192)), onProgress)
			require.NoError(t, err)
			require.NoError(t, <-bodyResult)

			// Reads after completion are not reported, so 100 percent stays the last event
			require.NotEmpty(t, events)
			require.InDelta(t, 100, events[len(events)-1].Percentage, 0.001)
			for _, event := range events[:len(events)-1] {
				require.Less(t, event.Percentage, 100.0)
			}
			transport.assertDone()
		})
	}
}

func TestGetStreamValidatesAddressingBeforeTransport(t *testing.T) {
	tests := []struct {
		name      string
		client    func(*testing.T) (*Client, *mockTransport)
		target    string
		parameter string
		errorText string
	}{
		{name: "empty target", client: newMockClientWithoutHandlers, target: "", parameter: "urlOrPathname", errorText: "URL or pathname is required"},
		{name: "malformed URL", client: newMockClientWithoutHandlers, target: "https://%", parameter: "urlOrPathname", errorText: "parse blob URL"},
		{name: "foreign URL", client: newMockClientWithoutHandlers, target: "https://example.com/a.txt", parameter: "urlOrPathname", errorText: "URL does not point to a Vercel Blob store"},
		{name: "unencrypted private URL", client: newMockClientWithoutHandlers, target: "http://storeid.private.blob.vercel-storage.com/a.txt", parameter: "urlOrPathname", errorText: "a private blob URL must use https"},
		{name: "double slash pathname", client: newMockClientWithoutHandlers, target: "a//b", parameter: "pathname", errorText: `pathname cannot contain "//"`},
		{name: "dotted pathname", client: newMockClientWithoutHandlers, target: "dir/../a.txt", parameter: "pathname", errorText: `"." or ".." segments`},
		{name: "dotted URL", client: newMockClientWithoutHandlers, target: `https://storeid.public.blob.vercel-storage.com/dir\..\a.txt`, parameter: "urlOrPathname", errorText: `"." or ".." segments`},
		{name: "missing store ID", client: newOIDCClientWithoutStore, target: "a.txt", parameter: "urlOrPathname", errorText: "a store ID is required when downloading by pathname"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// Resolve and validate object addressing before issuing a request
			client, transport := test.client(t)
			stream, err := client.GetStream(t.Context(), test.target, nil)

			require.Nil(t, stream.Body)
			require.ErrorContains(t, err, test.errorText)
			require.ErrorIs(t, err, ErrInvalidInput)
			var validationErr *ValidationError
			require.ErrorAs(t, err, &validationErr)
			require.Equal(t, test.parameter, validationErr.Parameter)
			transport.assertDone()
		})
	}
}

func TestGetStreamSupportsFullURLsHeadersAndMetadataFallbacks(t *testing.T) {
	// Track ownership and ensure the body remains untouched on return
	responseBody := &trackingReadCloser{reader: strings.NewReader("content")}
	client, transport := newMockClient(t, func(req *http.Request) *http.Response {
		require.Equal(t, "store.public.blob.vercel-storage.com", req.URL.Host)
		require.Equal(t, "/folder/a%20b.txt", req.URL.EscapedPath())
		require.Equal(t, "custom-value", req.Header.Get("X-Custom"))
		require.Equal(t, userAgent, req.Header.Get("User-Agent"), "an object request identifies the SDK too")
		require.Equal(t, "Bearer override", req.Header.Get("Authorization"))
		headers := http.Header{
			"Content-Length": []string{"invalid"},
			"Last-Modified":  []string{"invalid"},
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     http.StatusText(http.StatusOK),
			Header:     headers,
			Body:       responseBody,
		}
	})
	headers := http.Header{
		"X-Custom":      []string{"custom-value"},
		"Authorization": []string{"Bearer override"},
	}

	// Metadata falls back safely when optional headers are missing or malformed
	stream, err := client.GetStream(t.Context(), "https://store.public.blob.vercel-storage.com/folder/a%20b.txt", &GetOptions{Headers: headers})
	require.NoError(t, err)
	require.Zero(t, responseBody.readCalls)
	require.Zero(t, responseBody.closeCalls)
	require.Equal(t, "folder/a%20b.txt", stream.Pathname)
	require.Zero(t, stream.Size)
	require.WithinDuration(t, time.Now(), stream.UploadedAt, time.Minute)
	require.Equal(t, "application/octet-stream", stream.ContentType)

	// Streaming callers own the successful response body
	data, err := io.ReadAll(stream.Body)
	require.NoError(t, err)
	require.Equal(t, "content", string(data))
	err = stream.Body.Close()
	require.NoError(t, err)
	require.Equal(t, 1, responseBody.closeCalls)
	transport.assertDone()
}

func TestGetSendsTheTokenOnlyToPrivateBlobs(t *testing.T) {
	const authorization = "Bearer vercel_blob_rw_storeid_secret"
	tests := []struct {
		name          string
		access        Access
		target        string
		authorization string
	}{
		{name: "public pathname", access: AccessPublic, target: "a.txt"},
		{name: "public URL", access: AccessPublic, target: "https://storeid.public.blob.vercel-storage.com/a.txt"},
		{name: "unencrypted public URL", access: AccessPublic, target: "http://storeid.public.blob.vercel-storage.com/a.txt"},
		{name: "private URL from a public client", access: AccessPublic, target: "https://storeid.private.blob.vercel-storage.com/a.txt", authorization: authorization},
		{name: "uppercase private host", access: AccessPublic, target: "https://storeid.PRIVATE.Blob.Vercel-Storage.com/a.txt", authorization: authorization},
		{name: "public URL from a private client", access: AccessPrivate, target: "https://storeid.public.blob.vercel-storage.com/a.txt"},
		{name: "private pathname", access: AccessPrivate, target: "a.txt", authorization: authorization},
		{name: "URL naming no access from a private client", access: AccessPrivate, target: "https://storeid.blob.vercel-storage.com/a.txt", authorization: authorization},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client, transport := newMockClientWithAccess(t, test.access, func(req *http.Request) *http.Response {
				require.Equal(t, test.authorization, req.Header.Get("Authorization"))
				return mockResponse(http.StatusOK, "content", nil)
			})

			downloaded, err := client.Get(t.Context(), test.target, nil)
			require.NoError(t, err)
			require.Equal(t, "content", string(downloaded.Data))
			transport.assertDone()
		})
	}
}

func TestGetByPathnameEscapesEachSegment(t *testing.T) {
	tests := []struct {
		pathname    string
		escapedPath string
	}{
		{pathname: "dir/q?x=1#y.txt", escapedPath: "dir/q%3Fx%3D1%23y.txt"},
		{pathname: "a%20b.txt", escapedPath: "a%2520b.txt"},
		{pathname: `back\slash.txt`, escapedPath: "back%5Cslash.txt"},
		{pathname: "plus+sign & ampersand=.txt", escapedPath: "plus%2Bsign%20%26%20ampersand%3D.txt"},
		{pathname: "folder name/héllo wörld (1).txt", escapedPath: "folder%20name/h%C3%A9llo%20w%C3%B6rld%20(1).txt"},
		{pathname: "unreserved-_.!~*'().txt", escapedPath: "unreserved-_.!~*'().txt"},
		{pathname: "folder/", escapedPath: "folder/"},
	}

	for _, test := range tests {
		t.Run(test.pathname, func(t *testing.T) {
			client, transport := newMockClient(t, func(req *http.Request) *http.Response {
				require.Equal(t, "/"+test.escapedPath, req.URL.EscapedPath())
				return mockResponse(http.StatusOK, "content", nil)
			})

			downloaded, err := client.Get(t.Context(), test.pathname, nil)
			require.NoError(t, err)
			require.Equal(t, "https://storeid.public.blob.vercel-storage.com/"+test.escapedPath, downloaded.URL)
			require.Equal(t, test.pathname, downloaded.Pathname)
			transport.assertDone()
		})
	}
}

func TestDownloadSizeComesFromContentLength(t *testing.T) {
	tests := []struct {
		name          string
		contentLength string
		body          string
		want          int64
	}{
		{name: "missing", body: "content", want: 0},
		{name: "empty", contentLength: "0", want: 0},
		{name: "known", contentLength: "7", body: "content", want: 7},
		{name: "malformed", contentLength: "invalid", body: "content", want: 0},
		{name: "negative", contentLength: "-2", body: "content", want: 0},
		{name: "signed", contentLength: "+7", body: "content", want: 0},
		{name: "overflow", contentLength: "9223372036854775808", body: "content", want: 0},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			handler := func(_ *http.Request) *http.Response {
				headers := make(http.Header)
				if test.contentLength != "" {
					headers.Set("Content-Length", test.contentLength)
				}
				return mockResponse(http.StatusOK, test.body, headers)
			}
			//nolint:bodyclose // Get closes its response; the streaming response is closed below
			client, transport := newMockClient(t, handler, handler)

			downloaded, err := client.Get(t.Context(), "a.txt", nil)
			require.NoError(t, err)
			require.Equal(t, test.want, downloaded.Size, "buffering must not replace a missing header with a computed length")
			require.Equal(t, test.body, string(downloaded.Data))

			stream, err := client.GetStream(t.Context(), "a.txt", nil)
			require.NoError(t, err)
			require.Equal(t, test.want, stream.Size)
			require.NoError(t, stream.Body.Close())
			transport.assertDone()
		})
	}
}

func TestGetResponseBodyLifecycle(t *testing.T) {
	readErr := errors.New("read failed")
	closeErr := errors.New("close failed")
	modifiedBody := &trackingReadCloser{reader: strings.NewReader("ignored")}
	missingBody := &trackingReadCloser{reader: strings.NewReader("missing")}
	serviceBody := &trackingReadCloser{reader: strings.NewReader("unavailable")}
	successBody := &trackingReadCloser{reader: strings.NewReader("success")}
	readFailureBody := &trackingReadCloser{reader: &partialErrorReader{data: []byte("partial"), err: readErr}, closeErr: closeErr}
	closeFailureBody := &trackingReadCloser{reader: strings.NewReader("content"), closeErr: closeErr}

	// Prepare every direct-download ownership path
	client, transport := newMockClient(t,
		func(_ *http.Request) *http.Response { return responseWithBody(http.StatusNotModified, modifiedBody) },
		func(_ *http.Request) *http.Response { return responseWithBody(http.StatusNotFound, missingBody) },
		func(_ *http.Request) *http.Response {
			return responseWithBody(http.StatusServiceUnavailable, serviceBody)
		},
		func(_ *http.Request) *http.Response { return responseWithBody(http.StatusOK, successBody) },
		func(_ *http.Request) *http.Response { return responseWithBody(http.StatusOK, readFailureBody) },
		func(_ *http.Request) *http.Response { return responseWithBody(http.StatusOK, closeFailureBody) },
	)

	// Status-only and rejected responses are closed internally
	downloaded, err := client.Get(t.Context(), "modified.txt", nil)
	require.ErrorIs(t, err, ErrNotModified)
	require.Nil(t, downloaded.Data)
	stream, err := client.GetStream(t.Context(), "missing.txt", nil)
	require.ErrorIs(t, err, ErrNotFound)
	require.Nil(t, stream.Body)
	_, err = client.GetStream(t.Context(), "service.txt", nil)
	require.ErrorIs(t, err, ErrServiceUnavailable)

	// Buffered downloads close after success and all read failures
	downloaded, err = client.Get(t.Context(), "success.txt", nil)
	require.NoError(t, err)
	require.Equal(t, "success", string(downloaded.Data))
	_, err = client.Get(t.Context(), "read-failure.txt", nil)
	require.ErrorIs(t, err, readErr)
	require.NotErrorIs(t, err, closeErr)
	_, err = client.Get(t.Context(), "close-failure.txt", nil)
	require.ErrorIs(t, err, closeErr)

	// Every internally owned response is closed exactly once
	require.Equal(t, 1, modifiedBody.closeCalls)
	require.Equal(t, 1, missingBody.closeCalls)
	require.Equal(t, 1, serviceBody.closeCalls)
	require.Equal(t, 1, successBody.closeCalls)
	require.Equal(t, 1, readFailureBody.closeCalls)
	require.Equal(t, 1, closeFailureBody.closeCalls)
	transport.assertDone()
}

func TestGetStreamTransportErrorsPreserveCancellationAndCause(t *testing.T) {
	transportErr := errors.New("download transport failed")
	// #nosec G101 -- not a secret
	client, err := NewFromToken("vercel_blob_rw_storeid_secret", &ClientOptions{
		HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, transportErr
		})},
		APIURL: "https://api.example.test/blob",
	})
	require.NoError(t, err)

	t.Run("ordinary failure", func(t *testing.T) {
		// Preserve the direct-download transport error
		_, err := client.GetStream(t.Context(), "a.txt", nil)
		require.ErrorIs(t, err, transportErr)
		require.NotErrorIs(t, err, ErrRequestAborted)
	})

	t.Run("canceled request", func(t *testing.T) {
		// Classify direct-download cancellation consistently with API requests
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := client.GetStream(ctx, "a.txt", nil)
		require.ErrorIs(t, err, ErrRequestAborted)
		require.ErrorIs(t, err, context.Canceled)
	})
}

func TestDownloadURLValidationAndReplacement(t *testing.T) {
	t.Run("replace existing value", func(t *testing.T) {
		// Preserve unrelated query values while replacing download
		result, err := DownloadURL("https://store.public.blob.vercel-storage.com/a.txt?download=0&x=1")
		require.NoError(t, err)
		require.Equal(t, "https://store.public.blob.vercel-storage.com/a.txt?download=1&x=1", result)
	})

	tests := []struct {
		name      string
		input     string
		errorText string
	}{
		{name: "relative URL", input: "/a.txt", errorText: "blob URL must be absolute"},
		{name: "malformed URL", input: "https://%", errorText: "parse blob URL"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// Reject values that cannot identify an absolute object URL
			result, err := DownloadURL(test.input)
			require.Empty(t, result)
			require.ErrorContains(t, err, test.errorText)
			require.ErrorIs(t, err, ErrInvalidInput)
		})
	}
}

func TestClientSupportsConcurrentDownloads(t *testing.T) {
	// Route each request independently through one shared client
	// #nosec G101 -- not a secret
	client, err := NewFromToken("vercel_blob_rw_storeid_secret", &ClientOptions{
		HTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			pathname := strings.TrimPrefix(req.URL.Path, "/")
			return mockResponse(http.StatusOK, pathname, nil), nil
		})},
		APIURL: "https://api.example.test/blob",
	})
	require.NoError(t, err)
	type downloadResult struct {
		pathname string
		data     string
		err      error
	}
	results := make(chan downloadResult, 16)
	var waitGroup sync.WaitGroup

	// Run enough requests concurrently for the race detector to exercise shared state
	for index := range 16 {
		pathname := fmt.Sprintf("files/%02d.txt", index)
		waitGroup.Go(func() {
			downloaded, downloadErr := client.Get(context.Background(), pathname, nil)
			if downloadErr != nil {
				results <- downloadResult{pathname: pathname, err: downloadErr}
				return
			}
			results <- downloadResult{pathname: pathname, data: string(downloaded.Data)}
		})
	}
	waitGroup.Wait()
	close(results)

	// Each response remains associated with its originating pathname
	seen := make(map[string]bool)
	for result := range results {
		require.NoError(t, result.err)
		require.Equal(t, result.pathname, result.data)
		seen[result.pathname] = true
	}
	require.Len(t, seen, 16)
}

func newMockClientWithoutHandlers(t *testing.T) (*Client, *mockTransport) {
	t.Helper()

	return newMockClient(t)
}

// newOIDCClientWithoutStore authenticates with a token that names no store, which NewFromToken accepts and leaves without a store ID
func newOIDCClientWithoutStore(t *testing.T) (*Client, *mockTransport) {
	t.Helper()

	transport := &mockTransport{t: t}
	client, err := NewFromToken("oidc-token", &ClientOptions{
		HTTPClient: &http.Client{Transport: transport},
		APIURL:     "https://api.example.test/blob",
	})
	require.NoError(t, err)

	return client, transport
}
