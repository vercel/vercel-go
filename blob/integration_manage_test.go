//go:build token_test

package blob

import (
	"net/http"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIntegrationHeadResolvesURLsAndPathnames(t *testing.T) {
	for _, store := range requireStores(t) {
		t.Run(store.name, func(t *testing.T) {
			client := newStoreClient(t, store)
			ctx := testContext(t)
			data := randomData(t, 4<<10)
			created := putTestObject(t, ctx, client, "described.bin", data)

			byURL, err := client.Head(ctx, created.URL, nil)
			require.NoError(t, err)
			require.Equal(t, created.Pathname, byURL.Pathname)
			require.Equal(t, created.URL, byURL.URL)
			require.Equal(t, created.ETag, byURL.ETag)
			require.Equal(t, int64(len(data)), byURL.Size)
			require.NotEmpty(t, byURL.ContentType)
			require.False(t, byURL.UploadedAt.IsZero())

			// Pathname addressing resolves the store from the read-write token
			byPathname, err := client.Head(ctx, created.Pathname, nil)
			require.NoError(t, err)
			require.Equal(t, byURL.URL, byPathname.URL)
			require.Equal(t, byURL.ETag, byPathname.ETag)
			require.Equal(t, byURL.Size, byPathname.Size)

			// A missing object is a classified error rather than an empty result
			absent := testPathname(t, "absent.bin")
			_, err = client.Head(ctx, absent, nil)
			blobError := requireBlobError(t, err)
			require.ErrorIs(t, err, ErrNotFound)
			require.Equal(t, http.StatusNotFound, blobError.StatusCode)

			// The typed error names the blob the caller asked about
			var notFoundErr *NotFoundError
			require.ErrorAs(t, err, &notFoundErr)
			require.Equal(t, absent, notFoundErr.URLOrPathname)
		})
	}
}

func TestIntegrationListPaginatesAndFoldsPrefixes(t *testing.T) {
	for _, store := range requireStores(t) {
		t.Run(store.name, func(t *testing.T) {
			client := newStoreClient(t, store)
			ctx := testContext(t)
			prefix := testPrefix(t)

			// Three objects at the top level and one inside a nested folder
			expected := make([]string, 0, 4)
			for index := range 3 {
				created := putTestObject(t, ctx, client, "top-"+strconv.Itoa(index)+".txt", []byte("top "+strconv.Itoa(index)))
				expected = append(expected, created.Pathname)
			}
			nested := putTestObject(t, ctx, client, "nested/leaf.txt", []byte("leaf"))
			expected = append(expected, nested.Pathname)

			// Listings become consistent shortly after the last write
			eventually(t, "every uploaded object appears under "+prefix, func() bool {
				return len(listAll(t, ctx, client, prefix)) == len(expected)
			})
			require.ElementsMatch(t, expected, blobPathnames(listAll(t, ctx, client, prefix)))

			// A page size smaller than the result set must still return every object
			pages := 0
			seen := make([]string, 0, len(expected))
			cursor := ""
			for {
				page, err := client.List(ctx, &ListOptions{Prefix: prefix, Limit: 1, Cursor: cursor})
				require.NoError(t, err)
				require.LessOrEqual(t, len(page.Blobs), 1)

				seen = append(seen, blobPathnames(page.Blobs)...)
				pages++
				require.Less(t, pages, 20, "pagination did not terminate")
				if !page.HasMore {
					break
				}
				require.NotEmpty(t, page.Cursor)
				cursor = page.Cursor
			}
			require.GreaterOrEqual(t, pages, len(expected))
			require.ElementsMatch(t, expected, seen)

			// Folded mode replaces the nested object with the folder containing it
			folded, err := client.List(ctx, &ListOptions{Prefix: prefix, Mode: ListModeFolded})
			require.NoError(t, err)
			require.Contains(t, folded.Folders, prefix+"nested/")
			require.NotContains(t, blobPathnames(folded.Blobs), nested.Pathname)
			require.Contains(t, blobPathnames(folded.Blobs), prefix+"top-0.txt")

			// Expanded mode is the default and never folds
			expanded, err := client.List(ctx, &ListOptions{Prefix: prefix, Mode: ListModeExpanded})
			require.NoError(t, err)
			require.Empty(t, expanded.Folders)
			require.Contains(t, blobPathnames(expanded.Blobs), nested.Pathname)

			// An unrelated prefix returns an empty page instead of an error
			empty, err := client.List(ctx, &ListOptions{Prefix: prefix + "does-not-exist/"})
			require.NoError(t, err)
			require.Empty(t, empty.Blobs)
			require.False(t, empty.HasMore)
		})
	}
}

func TestIntegrationCreateFolderPublishesAMarker(t *testing.T) {
	for _, store := range requireStores(t) {
		t.Run(store.name, func(t *testing.T) {
			client := newStoreClient(t, store)
			ctx := testContext(t)
			prefix := testPrefix(t)

			// The trailing slash is added for the caller when it is missing
			folder, err := client.CreateFolder(ctx, prefix+"reports", nil)
			require.NoError(t, err)
			deleteOnCleanup(t, ctx, client, folder.URL)
			require.Equal(t, prefix+"reports/", folder.Pathname)
			require.NotEmpty(t, folder.URL)

			// The marker is a zero-byte object
			head, err := client.Head(ctx, folder.URL, nil)
			require.NoError(t, err)
			require.Zero(t, head.Size)
			require.Equal(t, folder.Pathname, head.Pathname)

			eventually(t, "the folder marker appears under "+prefix, func() bool {
				return len(listAll(t, ctx, client, prefix)) == 1
			})

			folded, err := client.List(ctx, &ListOptions{Prefix: prefix, Mode: ListModeFolded})
			require.NoError(t, err)
			require.Contains(t, folded.Folders, folder.Pathname)
		})
	}
}

func TestIntegrationDeleteRemovesObjects(t *testing.T) {
	for _, store := range requireStores(t) {
		t.Run(store.name, func(t *testing.T) {
			client := newStoreClient(t, store)
			ctx := testContext(t)

			// Deleting by URL
			byURL := putTestObject(t, ctx, client, "delete-by-url.txt", []byte("one"))
			err := client.Delete(ctx, byURL.URL, nil)
			require.NoError(t, err)
			requireObjectAbsent(t, ctx, client, byURL.URL)

			// Deleting by pathname
			byPathname := putTestObject(t, ctx, client, "delete-by-pathname.txt", []byte("two"))
			err = client.Delete(ctx, byPathname.Pathname, nil)
			require.NoError(t, err)
			requireObjectAbsent(t, ctx, client, byPathname.URL)

			// Deleting something that is already gone is not an error
			err = client.Delete(ctx, byPathname.URL, nil)
			require.NoError(t, err)

			// Deleting several objects in one request
			first := putTestObject(t, ctx, client, "delete-many-1.txt", []byte("three"))
			second := putTestObject(t, ctx, client, "delete-many-2.txt", []byte("four"))
			err = client.DeleteMany(ctx, []string{first.URL, second.URL}, nil)
			require.NoError(t, err)
			requireObjectAbsent(t, ctx, client, first.URL)
			requireObjectAbsent(t, ctx, client, second.URL)
		})
	}
}

func TestIntegrationConditionalDeleteMatchesETag(t *testing.T) {
	for _, store := range requireStores(t) {
		t.Run(store.name, func(t *testing.T) {
			client := newStoreClient(t, store)
			ctx := testContext(t)
			data := []byte("guarded")
			guarded := putTestObject(t, ctx, client, "guarded.txt", data)
			require.NotEmpty(t, guarded.ETag)

			// A stale ETag must leave the object in place
			stale := mutateETag(guarded.ETag)
			err := client.Delete(ctx, guarded.URL, &DeleteOptions{IfMatch: stale})
			require.ErrorIs(t, err, ErrPreconditionFailed)
			requireObjectContent(t, ctx, client, store, guarded.URL, data)

			// The typed error reports the validator the caller required
			var preconditionErr *PreconditionFailedError
			require.ErrorAs(t, err, &preconditionErr)
			require.Equal(t, stale, preconditionErr.IfMatch)

			// The current ETag authorizes the deletion
			err = client.Delete(ctx, guarded.URL, &DeleteOptions{IfMatch: guarded.ETag})
			require.NoError(t, err)
			requireObjectAbsent(t, ctx, client, guarded.URL)
		})
	}
}
