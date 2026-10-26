package blob_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"

	"github.com/vercel/vercel-go/blob"
)

//nolint:testableexamples // Running this example requires a real Blob store and credentials
func ExampleMultipartUploader_Complete() {
	ctx := context.Background()
	client, err := blob.NewFromEnv(nil)
	if err != nil {
		log.Print(err)
		return
	}

	uploader, err := client.NewMultipartUploader(ctx, "hello.txt", nil)
	if err != nil {
		log.Print(err)
		return
	}

	part, err := uploader.UploadPart(ctx, 1, []byte("hello"))
	if err != nil {
		log.Print(err)
		return
	}

	result, err := uploader.Complete(ctx, []blob.UploadedPart{part.UploadedPart})
	if err != nil {
		log.Print(err)
		return
	}
	fmt.Println(result.URL)
}

//nolint:testableexamples // Running this example requires a real Blob store and credentials
func ExampleClient_GetStream_conditional() {
	ctx := context.Background()
	client, err := blob.NewFromEnv(nil)
	if err != nil {
		log.Print(err)
		return
	}

	result, err := client.GetStream(ctx, "hello.txt", &blob.GetOptions{
		IfNoneMatch: `"cached-etag"`,
	})
	if errors.Is(err, blob.ErrNotModified) {
		fmt.Println("Use the cached content")
		return
	}
	if err != nil {
		log.Print(err)
		return
	}
	defer func() {
		closeErr := result.Body.Close()
		if closeErr != nil {
			log.Print(closeErr)
		}
	}()

	_, err = io.Copy(os.Stdout, result.Body)
	if err != nil {
		log.Print(err)
	}
}
