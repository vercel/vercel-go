//go:build token_test

package blob

import (
	"bytes"
	"net/http"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

// minimumMultipartPartSize is the smallest body the service accepts for any part but the last
const minimumMultipartPartSize = 5 << 20

func TestIntegrationMultipartUploaderCombinesParts(t *testing.T) {
	for _, store := range requireStores(t) {
		t.Run(store.name, func(t *testing.T) {
			client := newStoreClient(t, store)
			ctx := testContext(t)
			pathname := testPathname(t, "uploader.bin")
			first := randomData(t, minimumMultipartPartSize)
			second := randomData(t, 64<<10)

			uploader, err := client.NewMultipartUploader(ctx, pathname, &MultipartOptions{ContentType: "application/octet-stream"})
			require.NoError(t, err)
			require.NotEmpty(t, uploader.Upload().Key)
			require.NotEmpty(t, uploader.Upload().UploadID)

			// A buffered part and a streamed part must be accepted by the same upload
			one, err := uploader.UploadPart(ctx, 1, first)
			require.NoError(t, err)
			require.Equal(t, 1, one.PartNumber)
			require.NotEmpty(t, one.ETag)

			two, err := uploader.UploadPartStream(ctx, 2, bytes.NewReader(second))
			require.NoError(t, err)
			require.Equal(t, 2, two.PartNumber)
			require.NotEmpty(t, two.ETag)
			require.NotEqual(t, one.ETag, two.ETag)

			result, err := uploader.Complete(ctx, []UploadedPart{one.UploadedPart, two.UploadedPart})
			require.NoError(t, err)
			deleteOnCleanup(t, ctx, client, result.URL)

			require.Equal(t, pathname, result.Pathname)
			require.NotEmpty(t, result.ETag)

			// Completion must concatenate the parts in the order they were numbered
			expected := slices.Concat(first, second)
			requireObjectContent(t, ctx, client, store, result.URL, expected)

			head, err := client.Head(ctx, result.URL, nil)
			require.NoError(t, err)
			require.Equal(t, int64(len(expected)), head.Size)
			require.Equal(t, "application/octet-stream", head.ContentType)
		})
	}
}

func TestIntegrationResumedMultipartUploadContinuesAnUpload(t *testing.T) {
	store := requireStore(t, "public")
	client := newStoreClient(t, store)
	ctx := testContext(t)
	pathname := testPathname(t, "resumed.bin")
	first := randomData(t, minimumMultipartPartSize)
	second := randomData(t, 32<<10)

	started, err := client.NewMultipartUploader(ctx, pathname, &MultipartOptions{ContentType: "application/octet-stream"})
	require.NoError(t, err)

	one, err := started.UploadPart(ctx, 1, first)
	require.NoError(t, err)
	require.NotEmpty(t, one.ETag)

	// The identifiers are everything another process needs, so the rest of the upload runs through an uploader that never created anything
	upload := started.Upload()
	require.NotEmpty(t, upload.Key)
	require.NotEmpty(t, upload.UploadID)
	resumed, err := client.ResumeMultipartUploader(pathname, upload, &MultipartOptions{ContentType: "application/octet-stream"})
	require.NoError(t, err)

	two, err := resumed.UploadPartStream(ctx, 2, bytes.NewReader(second))
	require.NoError(t, err)
	require.NotEmpty(t, two.ETag)

	result, err := resumed.Complete(ctx, []UploadedPart{one.UploadedPart, two.UploadedPart})
	require.NoError(t, err)
	deleteOnCleanup(t, ctx, client, result.URL)

	require.Equal(t, pathname, result.Pathname)
	requireObjectContent(t, ctx, client, store, result.URL, slices.Concat(first, second))
}

func TestIntegrationMultipartUploadsASingleSmallPart(t *testing.T) {
	for _, store := range requireStores(t) {
		t.Run(store.name, func(t *testing.T) {
			client := newStoreClient(t, store)
			ctx := testContext(t)
			data := []byte("a multipart upload smaller than one part")
			pathname := testPathname(t, "single-part.txt")

			// A body below the part size still has to produce exactly one part
			result, err := client.Put(ctx, pathname, data, &PutOptions{
				ContentType: "text/plain",
				Multipart:   true,
			})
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

func TestIntegrationMultipartStreamsABodyLargerThanOnePart(t *testing.T) {
	store := requireStore(t, "private")
	client := newStoreClient(t, store)
	ctx := testContext(t)
	pathname := testPathname(t, "chunked.bin")
	data := randomData(t, multipartPartSize+(1<<20))
	recorder := &progressRecorder{}

	// A stream of unknown length is split into bounded parts without buffering it in full
	result, err := client.PutStream(ctx, pathname, bytes.NewReader(data), &PutOptions{
		ContentType:      "application/octet-stream",
		Multipart:        true,
		OnUploadProgress: recorder.record,
	})
	require.NoError(t, err)
	deleteOnCleanup(t, ctx, client, result.URL)

	require.Equal(t, pathname, result.Pathname)
	requireObjectContent(t, ctx, client, store, result.URL, data)

	head, err := client.Head(ctx, result.URL, nil)
	require.NoError(t, err)
	require.Equal(t, int64(len(data)), head.Size)

	// Progress covers the source stream rather than the individual part requests
	requireCompleteProgress(t, recorder.snapshot(), int64(len(data)))
}

func TestIntegrationMultipartOverwriteRules(t *testing.T) {
	store := requireStore(t, "public")
	client := newStoreClient(t, store)
	ctx := testContext(t)
	pathname := testPathname(t, "replaced.txt")
	first := []byte("first multipart revision")
	second := []byte("second multipart revision")

	created, err := client.Put(ctx, pathname, first, &PutOptions{Multipart: true})
	require.NoError(t, err)
	deleteOnCleanup(t, ctx, client, created.URL)

	// The overwrite rules do not change when the upload is split into parts
	_, err = client.Put(ctx, pathname, second, &PutOptions{Multipart: true})
	blobError := requireBlobError(t, err)
	require.Less(t, blobError.StatusCode, http.StatusInternalServerError, "overwriting without permission is a client error")
	requireObjectContent(t, ctx, client, store, created.URL, first)

	replaced, err := client.Put(ctx, pathname, second, &PutOptions{
		Multipart:      true,
		AllowOverwrite: OverwriteAllow,
	})
	require.NoError(t, err)
	require.Equal(t, pathname, replaced.Pathname)
	requireObjectContent(t, ctx, client, store, created.URL, second)
}
