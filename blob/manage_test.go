package blob

import (
	"encoding/json"
	"io"
	"iter"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestHeadListCopyDeleteAndCreateFolder(t *testing.T) {
	uploadedAt := "2026-09-10T19:30:00Z"
	client, transport := newMockClient(t,
		func(req *http.Request) *http.Response {
			require.Equal(t, http.MethodGet, req.Method)
			require.Equal(t, "images/a.png", req.URL.Query().Get("url"))
			return mockResponse(http.StatusOK, `{"url":"https://storeid.public.blob.vercel-storage.com/images/a.png","downloadUrl":"https://storeid.public.blob.vercel-storage.com/images/a.png?download=1","pathname":"images/a.png","size":42,"contentType":"image/png","contentDisposition":"inline","cacheControl":"public, max-age=60","uploadedAt":"`+uploadedAt+`","etag":"etag-a"}`, nil)
		},
		func(req *http.Request) *http.Response {
			require.Equal(t, http.MethodGet, req.Method)
			require.Equal(t, "10", req.URL.Query().Get("limit"))
			require.Equal(t, "images/", req.URL.Query().Get("prefix"))
			require.Equal(t, "folded", req.URL.Query().Get("mode"))
			return mockResponse(http.StatusOK, `{"blobs":[{"url":"https://storeid.public.blob.vercel-storage.com/images/a.png","downloadUrl":"","pathname":"images/a.png","size":42,"uploadedAt":"`+uploadedAt+`","etag":"etag-a"}],"folders":["images/archive/"],"cursor":"next","hasMore":true}`, nil)
		},
		func(req *http.Request) *http.Response {
			require.Equal(t, http.MethodPut, req.Method)
			require.Equal(t, "https://storeid.public.blob.vercel-storage.com/images/a.png", req.URL.Query().Get("fromUrl"))
			require.Equal(t, "copies/a.png", req.URL.Query().Get("pathname"))
			require.Equal(t, "public", req.Header.Get("X-Vercel-Blob-Access"))

			// A copy the caller left unconfigured sends no optional write header
			require.Empty(t, req.Header.Get("X-Add-Random-Suffix"))
			require.Empty(t, req.Header.Get("X-Allow-Overwrite"))
			return mockResponse(http.StatusOK, `{"url":"https://storeid.public.blob.vercel-storage.com/copies/a.png","pathname":"copies/a.png","etag":"copy-etag"}`, nil)
		},
		func(req *http.Request) *http.Response {
			require.Equal(t, http.MethodPost, req.Method)
			require.Equal(t, "/blob/delete", req.URL.Path)
			require.Equal(t, "etag-a", req.Header.Get("X-If-Match"))
			payload, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			var decoded struct {
				URLs []string `json:"urls"`
			}
			err = json.Unmarshal(payload, &decoded)
			require.NoError(t, err)
			require.Len(t, decoded.URLs, 1)
			require.Equal(t, "images/a.png", decoded.URLs[0])
			return mockResponse(http.StatusOK, `{}`, nil)
		},
		func(req *http.Request) *http.Response {
			require.Equal(t, http.MethodPut, req.Method)
			require.Equal(t, "images/archive/", req.URL.Query().Get("pathname"))
			require.Equal(t, "public", req.Header.Get("X-Vercel-Blob-Access"))
			require.Equal(t, "0", req.Header.Get("X-Add-Random-Suffix"))
			return mockResponse(http.StatusOK, `{"url":"https://storeid.public.blob.vercel-storage.com/images/archive/","pathname":"images/archive/"}`, nil)
		},
	)

	blob, err := client.Head(t.Context(), "images/a.png", nil)
	require.NoError(t, err)
	require.Equal(t, int64(42), blob.Size)
	require.Equal(t, time.Date(2026, 9, 10, 19, 30, 0, 0, time.UTC), blob.UploadedAt)
	require.Equal(t, "public, max-age=60", blob.CacheControl)

	listed, err := client.List(t.Context(), &ListOptions{Limit: 10, Prefix: "images/", Mode: ListModeFolded})
	require.NoError(t, err)
	require.Equal(t, "next", listed.Cursor)
	require.Equal(t, time.Date(2026, 9, 10, 19, 30, 0, 0, time.UTC), listed.Blobs[0].UploadedAt)
	require.Equal(t, "images/archive/", listed.Folders[0])

	copied, err := client.Copy(t.Context(), "https://storeid.public.blob.vercel-storage.com/images/a.png", "copies/a.png", nil)
	require.NoError(t, err)
	require.Equal(t, "copy-etag", copied.ETag)

	err = client.Delete(t.Context(), "images/a.png", &DeleteOptions{IfMatch: "etag-a"})
	require.NoError(t, err)

	folder, err := client.CreateFolder(t.Context(), "images/archive", nil)
	require.NoError(t, err)
	require.Equal(t, "images/archive/", folder.Pathname)
	transport.assertDone()
}

func TestManagementValidationAvoidsRequests(t *testing.T) {
	tests := []struct {
		name      string
		call      func(*Client) error
		parameter string
		errorText string
	}{
		{
			name: "empty head target",
			call: func(client *Client) error {
				_, err := client.Head(t.Context(), "", nil)
				return err
			},
			parameter: "urlOrPathname",
			errorText: "URL or pathname is required",
		},
		{
			name: "negative list limit",
			call: func(client *Client) error {
				_, err := client.List(t.Context(), &ListOptions{Limit: -1})
				return err
			},
			parameter: "ListOptions.Limit",
			errorText: "list limit cannot be negative",
		},
		{
			name: "invalid list mode",
			call: func(client *Client) error {
				_, err := client.List(t.Context(), &ListOptions{Mode: "invalid"})
				return err
			},
			parameter: "ListOptions.Mode",
			errorText: "list mode must be",
		},
		{
			name: "negative page size",
			call: func(client *Client) error {
				return firstListAllError(client.ListAll(t.Context(), &ListAllOptions{Limit: -1}))
			},
			parameter: "ListAllOptions.Limit",
			errorText: "list limit cannot be negative",
		},
		{
			name: "invalid list all mode",
			call: func(client *Client) error {
				return firstListAllError(client.ListAll(t.Context(), &ListAllOptions{Mode: "invalid"}))
			},
			parameter: "ListAllOptions.Mode",
			errorText: "list mode must be",
		},
		{
			name: "empty delete target",
			call: func(client *Client) error {
				err := client.Delete(t.Context(), "", nil)
				return err
			},
			parameter: "urlOrPathname",
			errorText: "URL or pathname is required",
		},
		{
			name: "empty delete list",
			call: func(client *Client) error {
				err := client.DeleteMany(t.Context(), nil, nil)
				return err
			},
			parameter: "urlsOrPathnames",
			errorText: "at least one URL or pathname is required",
		},
		{
			name: "empty member",
			call: func(client *Client) error {
				err := client.DeleteMany(t.Context(), []string{"one", ""}, nil)
				return err
			},
			parameter: "urlsOrPathnames",
			errorText: "URL or pathname cannot be empty",
		},
		{
			name: "dotted head pathname",
			call: func(client *Client) error {
				_, err := client.Head(t.Context(), "dir/../parent.txt", nil)
				return err
			},
			parameter: "urlOrPathname",
			errorText: `"." or ".." segments`,
		},
		{
			name: "dotted head URL",
			call: func(client *Client) error {
				_, err := client.Head(t.Context(), "https://storeid.public.blob.vercel-storage.com/dir/%2e%2e/parent.txt", nil)
				return err
			},
			parameter: "urlOrPathname",
			errorText: `"." or ".." segments`,
		},
		{
			name: "dotted URL with an uppercase scheme",
			call: func(client *Client) error {
				_, err := client.Head(t.Context(), "HTTPS://storeid.public.blob.vercel-storage.com/dir/%2e%2e/parent.txt", nil)
				return err
			},
			parameter: "urlOrPathname",
			errorText: `"." or ".." segments`,
		},
		{
			name: "dotted delete target",
			call: func(client *Client) error {
				return client.Delete(t.Context(), "https://storeid.public.blob.vercel-storage.com/dir/../parent.txt", nil)
			},
			parameter: "urlOrPathname",
			errorText: `"." or ".." segments`,
		},
		{
			name: "dotted delete member",
			call: func(client *Client) error {
				return client.DeleteMany(t.Context(), []string{"one", "dir/./two"}, nil)
			},
			parameter: "urlsOrPathnames",
			errorText: `"." or ".." segments`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// Validate before authentication or transport work begins
			client, transport := newMockClient(t)
			err := test.call(client)

			require.ErrorContains(t, err, test.errorText)
			require.ErrorIs(t, err, ErrInvalidInput)
			var validationErr *ValidationError
			require.ErrorAs(t, err, &validationErr)
			require.Equal(t, test.parameter, validationErr.Parameter)
			transport.assertDone()
		})
	}
}

// firstListAllError drains an iteration and returns its first error, which is where ListAll reports a rejected page
func firstListAllError(blobs iter.Seq2[Info, error]) error {
	for _, err := range blobs {
		if err != nil {
			return err
		}
	}

	return nil
}

func TestListAllPagesThroughTheCursor(t *testing.T) {
	// Three pages prove the iterator follows the cursor and stops when the service says so
	client, transport := newMockClient(t,
		func(req *http.Request) *http.Response {
			require.Empty(t, req.URL.Query().Get("cursor"))
			require.Equal(t, "images/", req.URL.Query().Get("prefix"))
			return mockResponse(http.StatusOK, `{"blobs":[{"pathname":"images/a.png"}],"cursor":"page-2","hasMore":true}`, nil)
		},
		func(req *http.Request) *http.Response {
			require.Equal(t, "page-2", req.URL.Query().Get("cursor"))
			return mockResponse(http.StatusOK, `{"blobs":[{"pathname":"images/b.png"}],"cursor":"page-3","hasMore":true}`, nil)
		},
		func(req *http.Request) *http.Response {
			require.Equal(t, "page-3", req.URL.Query().Get("cursor"))
			return mockResponse(http.StatusOK, `{"blobs":[{"pathname":"images/c.png"}],"cursor":"","hasMore":false}`, nil)
		},
	)

	var pathnames []string
	for blob, err := range client.ListAll(t.Context(), &ListAllOptions{Prefix: "images/"}) {
		require.NoError(t, err)
		pathnames = append(pathnames, blob.Pathname)
	}

	require.Equal(t, []string{"images/a.png", "images/b.png", "images/c.png"}, pathnames)
	transport.assertDone()
}

func TestListAllStopsEarlyAndReportsFailures(t *testing.T) {
	t.Run("caller breaks", func(t *testing.T) {
		// Breaking out of the range must not request the next page
		client, transport := newMockClient(t, func(_ *http.Request) *http.Response {
			return mockResponse(http.StatusOK, `{"blobs":[{"pathname":"a.txt"},{"pathname":"b.txt"}],"cursor":"page-2","hasMore":true}`, nil)
		})

		var seen []string
		for blob, err := range client.ListAll(t.Context(), nil) {
			require.NoError(t, err)
			seen = append(seen, blob.Pathname)
			break
		}

		require.Equal(t, []string{"a.txt"}, seen)
		transport.assertDone()
	})

	t.Run("page fails", func(t *testing.T) {
		// A failing page yields one error and ends the iteration
		client, transport := newMockClient(t,
			func(_ *http.Request) *http.Response {
				return mockResponse(http.StatusOK, `{"blobs":[{"pathname":"a.txt"}],"cursor":"page-2","hasMore":true}`, nil)
			},
			func(_ *http.Request) *http.Response {
				return mockResponse(http.StatusServiceUnavailable, `{"error":{"code":"service_unavailable"}}`, nil)
			},
		)

		var blobs []Info
		var errs []error
		for blob, err := range client.ListAll(t.Context(), nil) {
			blobs = append(blobs, blob)
			errs = append(errs, err)
		}

		require.Len(t, blobs, 2)
		require.NoError(t, errs[0])
		require.ErrorIs(t, errs[1], ErrServiceUnavailable)
		require.Equal(t, Info{}, blobs[1])
		transport.assertDone()
	})

	t.Run("more pages without a cursor", func(t *testing.T) {
		// An empty cursor ends the listing even when the service still reports more
		client, transport := newMockClient(t, func(_ *http.Request) *http.Response {
			return mockResponse(http.StatusOK, `{"blobs":[{"pathname":"a.txt"}],"cursor":"","hasMore":true}`, nil)
		})

		count := 0
		for range client.ListAll(t.Context(), nil) {
			count++
		}

		require.Equal(t, 1, count)
		transport.assertDone()
	})
}

func TestDeleteManyEncodesAllTargets(t *testing.T) {
	// Capture the public multi-delete wire contract
	client, transport := newMockClient(t, func(req *http.Request) *http.Response {
		require.Equal(t, http.MethodPost, req.Method)
		require.Equal(t, "/blob/delete", req.URL.Path)
		require.Equal(t, "application/json", req.Header.Get("Content-Type"))
		require.Empty(t, req.Header.Get("X-If-Match"))
		body, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		var payload struct {
			URLs []string `json:"urls"`
		}
		err = json.Unmarshal(body, &payload)
		require.NoError(t, err)
		require.Equal(t, []string{"first.txt", "second.txt"}, payload.URLs)
		return mockResponse(http.StatusNoContent, "", nil)
	})

	// Preserve order because it is caller-visible in the request payload
	err := client.DeleteMany(t.Context(), []string{"first.txt", "second.txt"}, nil)
	require.NoError(t, err)
	transport.assertDone()
}

func TestListNormalizesEmptyCollectionsAndQueryOptions(t *testing.T) {
	// Return omitted collections for both list modes
	client, transport := newMockClient(t,
		func(req *http.Request) *http.Response {
			require.Equal(t, "cursor-value", req.URL.Query().Get("cursor"))
			require.Equal(t, "expanded", req.URL.Query().Get("mode"))
			require.Empty(t, req.URL.Query().Get("limit"))
			require.Empty(t, req.URL.Query().Get("prefix"))
			return mockResponse(http.StatusOK, `{}`, nil)
		},
		func(req *http.Request) *http.Response {
			require.Equal(t, "folded", req.URL.Query().Get("mode"))
			return mockResponse(http.StatusOK, `{}`, nil)
		},
	)

	// Expanded lists always return a stable blob slice
	expanded, err := client.List(t.Context(), &ListOptions{Cursor: "cursor-value", Mode: ListModeExpanded})
	require.NoError(t, err)
	require.NotNil(t, expanded.Blobs)
	require.Empty(t, expanded.Blobs)
	require.Nil(t, expanded.Folders)

	// Folded lists also return a stable folder slice
	folded, err := client.List(t.Context(), &ListOptions{Mode: ListModeFolded})
	require.NoError(t, err)
	require.NotNil(t, folded.Blobs)
	require.NotNil(t, folded.Folders)
	require.Empty(t, folded.Blobs)
	require.Empty(t, folded.Folders)
	transport.assertDone()
}

func TestCreateFolderPreservesTrailingSlashAndFollowsClientAccess(t *testing.T) {
	// Verify an existing marker suffix is not duplicated
	client, transport := newMockClientWithAccess(t, AccessPrivate, func(req *http.Request) *http.Response {
		require.Equal(t, "private/folder/", req.URL.Query().Get("pathname"))
		require.Equal(t, "private", req.Header.Get("X-Vercel-Blob-Access"))
		return mockResponse(http.StatusOK, `{"pathname":"private/folder/"}`, nil)
	})

	// The store class comes from the client, so a folder marker lands in the same store as every other write
	folder, err := client.CreateFolder(t.Context(), "private/folder/", nil)
	require.NoError(t, err)
	require.Equal(t, "private/folder/", folder.Pathname)
	transport.assertDone()
}
