//go:build token_test

package blob

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestIntegrationPutGetRoundTrip(t *testing.T) {
	for _, store := range requireStores(t) {
		t.Run(store.name, func(t *testing.T) {
			client := newStoreClient(t, store)
			ctx := testContext(t)
			data := randomData(t, 1<<20)
			pathname := testPathname(t, "round-trip.bin")

			// Upload with every metadata option the service echoes back
			result, err := client.Put(ctx, pathname, data, &PutOptions{
				ContentType:        "application/octet-stream",
				CacheControlMaxAge: 5 * time.Minute,
			})
			require.NoError(t, err)
			deleteOnCleanup(t, ctx, client, result.URL)

			require.Equal(t, pathname, result.Pathname)
			require.Equal(t, "application/octet-stream", result.ContentType)
			require.NotEmpty(t, result.ETag)
			require.Contains(t, result.URL, string(store.access)+".blob.vercel-storage.com")
			require.Contains(t, result.URL, "round-trip.bin")
			require.Contains(t, result.DownloadURL, "download=1")

			// Buffered download by URL
			buffered, err := client.Get(ctx, result.URL, nil)
			require.NoError(t, err)
			require.Equal(t, checksum(data), checksum(buffered.Data))
			require.Equal(t, "application/octet-stream", buffered.ContentType)

			// A Range header reads part of the object, which a service ignoring it would answer with the whole body
			ranged, err := client.Get(ctx, result.URL, &GetOptions{Headers: http.Header{"Range": []string{"bytes=0-3"}}})
			require.NoError(t, err)
			require.Equal(t, data[:4], ranged.Data)

			// Streaming download by pathname exercises store addressing derived from the token
			stream, err := client.GetStream(ctx, pathname, nil)
			require.NoError(t, err)
			streamed, err := io.ReadAll(stream.Body)
			closeErr := stream.Body.Close()
			require.NoError(t, err)
			require.NoError(t, closeErr)
			require.Equal(t, checksum(data), checksum(streamed))
			require.Equal(t, pathname, stream.Pathname)

			// Downloads can omit metadata headers; Head reports the stored metadata
			head, err := client.Head(ctx, result.URL, nil)
			require.NoError(t, err)
			require.Equal(t, pathname, head.Pathname)
			require.Equal(t, int64(len(data)), head.Size)
			require.Equal(t, "application/octet-stream", head.ContentType)
			require.Equal(t, result.ETag, head.ETag)
			require.Contains(t, head.CacheControl, "max-age=300")
			require.False(t, head.UploadedAt.IsZero())
		})
	}
}

func TestIntegrationPutInfersContentTypeAndAddsRandomSuffix(t *testing.T) {
	for _, store := range requireStores(t) {
		t.Run(store.name, func(t *testing.T) {
			client := newStoreClient(t, store)
			ctx := testContext(t)
			data := []byte("inferred content type")
			pathname := testPathname(t, "notes.txt")

			result, err := client.Put(ctx, pathname, data, &PutOptions{AddRandomSuffix: RandomSuffixEnabled})
			require.NoError(t, err)
			deleteOnCleanup(t, ctx, client, result.URL)

			// A random suffix keeps the folder and the extension while making the pathname unique
			require.NotEqual(t, pathname, result.Pathname)
			require.Equal(t, path.Dir(pathname), path.Dir(result.Pathname))
			require.True(t, strings.HasSuffix(result.Pathname, ".txt"), "pathname %q keeps its extension", result.Pathname)
			require.True(t, strings.HasPrefix(result.ContentType, "text/plain"), "content type %q is inferred from the extension", result.ContentType)

			requireObjectContent(t, ctx, client, store, result.URL, data)

			// The original pathname was never created
			_, err = client.Head(ctx, pathname, nil)
			require.ErrorIs(t, err, ErrNotFound)
		})
	}
}

func TestIntegrationPutStreamWithUnknownLength(t *testing.T) {
	for _, store := range requireStores(t) {
		t.Run(store.name, func(t *testing.T) {
			client := newStoreClient(t, store)
			ctx := testContext(t)
			data := randomData(t, 128<<10)
			pathname := testPathname(t, "streamed.bin")

			// PutStream never learns the body length, so the transport sends a chunked request
			result, err := client.PutStream(ctx, pathname, bytes.NewReader(data), &PutOptions{ContentType: "application/octet-stream"})
			require.NoError(t, err)
			deleteOnCleanup(t, ctx, client, result.URL)

			require.Equal(t, pathname, result.Pathname)
			requireObjectContent(t, ctx, client, store, result.URL, data)

			head, err := client.Head(ctx, result.URL, nil)
			require.NoError(t, err)
			require.Equal(t, int64(len(data)), head.Size)
		})
	}
}

func TestIntegrationPutReportsUploadProgress(t *testing.T) {
	for _, store := range requireStores(t) {
		t.Run(store.name, func(t *testing.T) {
			client := newStoreClient(t, store)
			ctx := testContext(t)
			data := randomData(t, 512<<10)
			recorder := &progressRecorder{}

			result, err := client.Put(ctx, testPathname(t, "progress.bin"), data, &PutOptions{OnUploadProgress: recorder.record})
			require.NoError(t, err)
			deleteOnCleanup(t, ctx, client, result.URL)

			requireCompleteProgress(t, recorder.snapshot(), int64(len(data)))
		})
	}
}

func TestIntegrationOverwriteRequiresExplicitPermission(t *testing.T) {
	for _, store := range requireStores(t) {
		t.Run(store.name, func(t *testing.T) {
			client := newStoreClient(t, store)
			ctx := testContext(t)
			pathname := testPathname(t, "overwritten.txt")
			first := []byte("first revision")
			second := []byte("second revision")

			created, err := client.Put(ctx, pathname, first, nil)
			require.NoError(t, err)
			deleteOnCleanup(t, ctx, client, created.URL)

			// Writing the same pathname again is rejected until the caller opts in
			_, err = client.Put(ctx, pathname, second, nil)
			blobError := requireBlobError(t, err)
			require.Less(t, blobError.StatusCode, http.StatusInternalServerError, "overwriting without permission is a client error")
			requireObjectContent(t, ctx, client, store, created.URL, first)

			// The same write succeeds once overwriting is allowed
			replaced, err := client.Put(ctx, pathname, second, &PutOptions{AllowOverwrite: OverwriteAllow})
			require.NoError(t, err)
			require.Equal(t, pathname, replaced.Pathname)
			require.NotEqual(t, created.ETag, replaced.ETag)
			requireObjectContent(t, ctx, client, store, created.URL, second)
		})
	}
}

func TestIntegrationConditionalPutMatchesETag(t *testing.T) {
	for _, store := range requireStores(t) {
		t.Run(store.name, func(t *testing.T) {
			client := newStoreClient(t, store)
			ctx := testContext(t)
			pathname := testPathname(t, "conditional.txt")
			original := []byte("original")
			updated := []byte("updated")

			created, err := client.Put(ctx, pathname, original, nil)
			require.NoError(t, err)
			deleteOnCleanup(t, ctx, client, created.URL)
			require.NotEmpty(t, created.ETag)

			// A stale ETag must leave the stored object untouched
			_, err = client.Put(ctx, pathname, updated, &PutOptions{
				AllowOverwrite: OverwriteAllow,
				IfMatch:        mutateETag(created.ETag),
			})
			require.ErrorIs(t, err, ErrPreconditionFailed)
			requireObjectContent(t, ctx, client, store, created.URL, original)

			// The current ETag authorizes the same replacement
			replaced, err := client.Put(ctx, pathname, updated, &PutOptions{
				AllowOverwrite: OverwriteAllow,
				IfMatch:        created.ETag,
			})
			require.NoError(t, err)
			require.NotEqual(t, created.ETag, replaced.ETag)
			requireObjectContent(t, ctx, client, store, created.URL, updated)
		})
	}
}

func TestIntegrationGetHandlesMissingAndUnmodifiedObjects(t *testing.T) {
	for _, store := range requireStores(t) {
		t.Run(store.name, func(t *testing.T) {
			client := newStoreClient(t, store)
			ctx := testContext(t)
			data := []byte("cached content")
			created := putTestObject(t, ctx, client, "conditional-get.txt", data)

			// Revalidate with the validator the object endpoint itself advertises
			downloaded, err := client.Get(ctx, created.URL, nil)
			require.NoError(t, err)
			validator := downloaded.Headers.Get("ETag")
			require.NotEmpty(t, validator)

			// A matching validator is reported as ErrNotModified, with the metadata of the object that did not change
			// Only an object the edge is holding gets revalidated, so that cannot be demanded of the first attempt
			t.Run("not modified", func(t *testing.T) {
				revalidated, unmodified := revalidateUntilNotModified(t, ctx, client, created.URL, &GetOptions{IfNoneMatch: validator})
				if !unmodified {
					t.Skip("the service kept answering 200 for a matching validator")
				}
				require.Equal(t, validator, revalidated.ETag)

				// The streaming form reports the same condition with nothing to close
				var stream GetStreamResult
				stream, err = client.GetStream(ctx, created.URL, &GetOptions{IfNoneMatch: validator})
				if errors.Is(err, ErrNotModified) {
					require.Nil(t, stream.Body, "an unmodified read leaves no body to close")
					return
				}

				require.NoError(t, err)
				require.NoError(t, stream.Body.Close())
			})

			// A missing object is an error that names what was addressed
			missing := testPathname(t, "never-uploaded.txt")
			_, err = client.Get(ctx, missing, nil)
			require.ErrorIs(t, err, ErrNotFound)

			var notFoundErr *NotFoundError
			require.ErrorAs(t, err, &notFoundErr)
			require.Equal(t, missing, notFoundErr.URLOrPathname)

			_, err = client.GetStream(ctx, missing, nil)
			require.ErrorIs(t, err, ErrNotFound)
		})
	}
}

func TestIntegrationSkipCacheReadsTheCurrentRevision(t *testing.T) {
	// The service answers cache=0 with "only available for private stores", so this is private only
	store := requireStore(t, "private")
	client := newStoreClient(t, store)
	ctx := testContext(t)
	pathname := testPathname(t, "revisions.txt")
	first := []byte("revision one")
	second := []byte("revision two")

	created, err := client.Put(ctx, pathname, first, nil)
	require.NoError(t, err)
	deleteOnCleanup(t, ctx, client, created.URL)

	// Read through the object CDN so the first revision can be cached
	cached, err := client.Get(ctx, created.URL, nil)
	require.NoError(t, err)
	require.Equal(t, first, cached.Data)

	_, err = client.Put(ctx, pathname, second, &PutOptions{AllowOverwrite: OverwriteAllow})
	require.NoError(t, err)

	// Bypassing the cache must always observe the replacement
	origin, err := client.Get(ctx, created.URL, &GetOptions{SkipCache: true})
	require.NoError(t, err)
	require.Equal(t, second, origin.Data)
}

func TestIntegrationSkipCacheIsRejectedForAPublicStore(t *testing.T) {
	store := requireStore(t, "public")
	client := newStoreClient(t, store)
	ctx := testContext(t)
	created := putTestObject(t, ctx, client, "cached-only.txt", []byte("public content"))

	// Asking a public store for origin is a request the service will not serve
	_, err := client.Get(ctx, created.URL, &GetOptions{SkipCache: true})
	blobError := requireBlobError(t, err)
	require.Contains(t, blobError.Message, "only available for private stores")
}

func TestIntegrationStoreAccessControlsAnonymousReads(t *testing.T) {
	for _, store := range requireStores(t) {
		t.Run(store.name, func(t *testing.T) {
			client := newStoreClient(t, store)
			ctx := testContext(t)
			data := []byte("visibility probe")
			created := putTestObject(t, ctx, client, "visibility.txt", data)

			statusCode, body, headers := downloadWithoutCredentials(t, ctx, created.URL)
			switch store.access {
			case AccessPublic:
				// A public store serves its objects to anyone holding the URL
				require.Equal(t, http.StatusOK, statusCode)
				require.Equal(t, data, body)
				require.True(t, strings.HasPrefix(headers.Get("Content-Type"), "text/plain"), "content type %q", headers.Get("Content-Type"))
			case AccessPrivate:
				// A private store requires the Authorization header the client adds
				require.GreaterOrEqual(t, statusCode, http.StatusBadRequest, "an unauthenticated read returned %d", statusCode)
				require.NotEqual(t, data, body)
			}
		})
	}
}

func TestIntegrationDownloadURLRequestsAnAttachment(t *testing.T) {
	for _, store := range requireStores(t) {
		t.Run(store.name, func(t *testing.T) {
			client := newStoreClient(t, store)
			ctx := testContext(t)
			data := []byte("attachment content")
			created := putTestObject(t, ctx, client, "attachment.txt", data)

			// The client builds the same download URL the service returns
			built, err := DownloadURL(created.URL)
			require.NoError(t, err)
			require.Contains(t, built, "download=1")

			attachment, err := client.Get(ctx, created.DownloadURL, nil)
			require.NoError(t, err)
			require.Equal(t, data, attachment.Data)
			require.Contains(t, attachment.Headers.Get("Content-Disposition"), "attachment")
		})
	}
}

func TestIntegrationPathnamesWithReservedCharacters(t *testing.T) {
	for _, store := range requireStores(t) {
		t.Run(store.name, func(t *testing.T) {
			client := newStoreClient(t, store)
			ctx := testContext(t)
			options := &GetOptions{SkipCache: store.access == AccessPrivate}

			for _, name := range []string{"folder name/héllo wörld (1).txt", "a%20b.txt", `back\slash.txt`, "q?x=1#frag.txt", "plus+sign.txt"} {
				data := []byte(name)
				pathname := testPathname(t, name)
				result, err := client.Put(ctx, pathname, data, nil)
				require.NoError(t, err, name)
				deleteOnCleanup(t, ctx, client, result.URL)
				require.Equal(t, pathname, result.Pathname)

				// A download by pathname has to build the URL the service returned, or it addresses another blob
				byPathname, err := client.Get(ctx, pathname, options)
				require.NoError(t, err, name)
				require.Equal(t, result.URL, byPathname.URL, name)
				require.Equal(t, data, byPathname.Data, name)
				requireObjectContent(t, ctx, client, store, result.URL, data)

				head, err := client.Head(ctx, result.URL, nil)
				require.NoError(t, err, name)
				require.Equal(t, pathname, head.Pathname, name)
			}
		})
	}
}

func TestIntegrationCopyDuplicatesAnExistingBlob(t *testing.T) {
	for _, store := range requireStores(t) {
		t.Run(store.name, func(t *testing.T) {
			client := newStoreClient(t, store)
			ctx := testContext(t)
			data := randomData(t, 64<<10)
			source := putTestObject(t, ctx, client, "copy-source.bin", data)
			destination := testPathname(t, "copy-destination.bin")

			copied, err := client.Copy(ctx, source.URL, destination, &CopyOptions{ContentType: "application/octet-stream"})
			require.NoError(t, err)
			deleteOnCleanup(t, ctx, client, copied.URL)

			require.Equal(t, destination, copied.Pathname)
			require.NotEqual(t, source.URL, copied.URL)
			requireObjectContent(t, ctx, client, store, copied.URL, data)

			// The source survives the copy
			requireObjectContent(t, ctx, client, store, source.URL, data)

			// Copying replaces an existing destination without the permission an upload demands
			// @vercel/blob documents allowOverwrite on copy, but the service enforces it on neither header value nor its absence
			replacement := randomData(t, 32<<10)
			replacementSource := putTestObject(t, ctx, client, "copy-replacement.bin", replacement)

			replaced, err := client.Copy(ctx, replacementSource.URL, destination, nil)
			require.NoError(t, err)
			require.Equal(t, destination, replaced.Pathname)
			requireObjectContent(t, ctx, client, store, replaced.URL, replacement)
		})
	}
}
