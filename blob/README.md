# Vercel Blob for Go

`github.com/vercel/vercel-go/blob` stores and retrieves files in [Vercel Blob](https://vercel.com/docs/vercel-blob) from Go. It works in Vercel Functions, in Vercel builds, and on any other server.

See the [reference on pkg.go.dev](https://pkg.go.dev/github.com/vercel/vercel-go/blob) for the full API documentation.

## Install

```sh
go get github.com/vercel/vercel-go/blob
```

The package requires Go 1.25 or newer.

```go
import "github.com/vercel/vercel-go/blob"
```

## Authentication

How you create a client depends on where your code runs:

| Where your code runs | Constructor | Credential |
| ---- | ---- | ---- |
| [Vercel Functions](#vercel-functions), including local development | `NewFromRequest` | Vercel OIDC token |
| [Vercel builds](#vercel-builds) | `NewFromEnv` | Vercel OIDC token |
| [Outside of Vercel](#outside-of-vercel) | `NewFromToken` | Read-write token |

On Vercel, prefer OIDC. An OIDC token is short-lived, and Vercel issues and rotates it for you, so there's no secret to store. It doesn't identify a store, though, so the client also needs the store ID. Vercel adds it to your project as `BLOB_STORE_ID` when you connect a Blob store.

### Vercel Functions

Create a client from the incoming request, at the start of every request:

```go
func handler(w http.ResponseWriter, r *http.Request) {
	client, err := blob.NewFromRequest(r, os.Getenv("BLOB_STORE_ID"), nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// Use client for the rest of this request
}
```

Vercel sends a fresh OIDC token with every request to a function, in the `x-vercel-oidc-token` header. `NewFromRequest` reads the header once, so don't share a client across requests: the token it holds expires.

#### Local development

The same code works on your machine. When a request has no `x-vercel-oidc-token` header, `NewFromRequest` reads the token from the `VERCEL_OIDC_TOKEN` environment variable instead.

- **With `vercel dev`**, the Vercel CLI sets `VERCEL_OIDC_TOKEN` and `BLOB_STORE_ID`, and refreshes the token before it expires.
- **With your own command**, such as `go run .`, run `vercel env pull` to write both variables to `.env.local`, then load that file into your environment. The development token expires after 12 hours, so pull again when it does.

Either way, the Blob store must be connected to your project's Development environment for these variables to exist.

#### Presigned uploads need a read-write token

An OIDC token can authenticate requests, but it can't sign [direct client uploads](#direct-client-uploads). `PresignUpload` and `CreateClientUploadToken` need a client created with the store's read-write token, both on Vercel and in local development:

```go
client, err := blob.NewFromToken(os.Getenv("BLOB_READ_WRITE_TOKEN"), nil)
```

Keep the token in a [sensitive environment variable](https://vercel.com/docs/environment-variables/sensitive-environment-variables).

### Vercel builds

Code that runs during a build, such as a step that uploads generated assets, has no incoming request to read a token from. Use `NewFromEnv` instead:

```go
client, err := blob.NewFromEnv(nil)
```

Vercel sets `VERCEL_OIDC_TOKEN` during builds, so when `BLOB_STORE_ID` is also set, there's nothing else to configure. If `VERCEL_OIDC_TOKEN` is empty, `NewFromEnv` reads the token from the file that `VERCEL_OIDC_TOKEN_FILE` points to.

**Don't use `NewFromEnv` in a function handler.** A deployed function gets its OIDC token in the request header, not in `VERCEL_OIDC_TOKEN`, so `NewFromEnv` falls back to `BLOB_READ_WRITE_TOKEN` there and fails without one.

### Outside of Vercel

On your own servers, in CI, or anywhere else Vercel doesn't issue an OIDC token, authenticate with the store's read-write token. Vercel adds it to your project as `BLOB_READ_WRITE_TOKEN` when you create the store. The token identifies its store, so you don't need a store ID:

```go
client, err := blob.NewFromToken(os.Getenv("BLOB_READ_WRITE_TOKEN"), nil)
```

`NewFromEnv` also works here, but it prefers OIDC whenever `BLOB_STORE_ID` and `VERCEL_OIDC_TOKEN` are both set. For that reason, don't copy a `.env.local` file from `vercel env pull` to a server: the client would use its development OIDC token, which stops working within 12 hours.

To load the token some other way, such as from a secret manager, pass a function to `NewFromTokenSource`. The client calls it before every request:

```go
client, err := blob.NewFromTokenSource(func(ctx context.Context) (string, error) {
	return loadTokenFromSecretManager(ctx)
}, nil)
```

If the function returns OIDC tokens instead of read-write tokens, also set `StoreID` in `NewFromTokenSourceOptions`.

### Private stores

A Blob store is public or private, and you choose when you create it. Clients use a public store by default. For a private store, set `Access`:

```go
client, err := blob.NewFromRequest(r, os.Getenv("BLOB_STORE_ID"), &blob.ClientOptions{
	Access: blob.AccessPrivate,
})
```

Every constructor accepts `ClientOptions` (`NewFromTokenSource` embeds it in `NewFromTokenSourceOptions`). It also lets you pass your own `*http.Client`, for example to set timeouts.

## Upload a file

`Put` uploads a byte slice and returns the new file's URL:

```go
uploaded, err := client.Put(ctx, "reports/latest.json", data, &blob.PutOptions{
	ContentType:    "application/json",
	AllowOverwrite: blob.OverwriteAllow,
})
if err != nil {
	return err
}

log.Println(uploaded.URL)
```

Vercel Blob refuses to replace an existing file unless you set `AllowOverwrite` to `OverwriteAllow`.  
When `ContentType` is empty, Vercel infers it from the pathname's extension.  
Other `PutOptions` fields set the cache lifetime, add a random suffix to the pathname, or report upload progress.

`PutStream` uploads from an `io.Reader`, without reading it all into memory first:

```go
file, err := os.Open("backup.tar.gz")
if err != nil {
	return err
}
defer file.Close()

uploaded, err := client.PutStream(ctx, "backups/backup.tar.gz", file, &blob.PutOptions{
	Multipart: true,
})
```

With `Multipart` set, the client sends the file in 8MB parts. Use it for large files, or when you don't know the size in advance.

## Download a file

`Get` downloads a file into memory:

```go
result, err := client.Get(ctx, "reports/latest.json", nil)
if err != nil {
	return err
}

log.Printf("%s: %d bytes", result.ContentType, len(result.Data))
```

`GetStream` returns the response body to read yourself, which suits large files. Close the body when you're done:

```go
result, err := client.GetStream(ctx, "backups/backup.tar.gz", nil)
if err != nil {
	return err
}
defer result.Body.Close()

// Stream the file to the HTTP response
_, err = io.Copy(w, result.Body)
```

Both accept a pathname or a full blob URL.  
`GetOptions` also supports conditional requests with `IfNoneMatch`, which return `ErrNotModified` when the file hasn't changed, and partial reads with a `Range` header.

To read a file's size and metadata without downloading it, use `Head`.

## Delete files

`Delete` removes one file, by pathname or URL:

```go
err := client.Delete(ctx, "reports/latest.json", nil)
```

`DeleteMany` removes several in one request:

```go
err := client.DeleteMany(ctx, []string{"reports/2025.json", "reports/2026.json"}, nil)
```

## Multipart uploads

`PutStream` with `Multipart` handles parts for you. To control them yourself, for example to upload parts in parallel or resume an interrupted upload, use a multipart uploader:

```go
uploader, err := client.NewMultipartUploader(ctx, "videos/talk.mp4", &blob.MultipartOptions{
	ContentType: "video/mp4",
})
if err != nil {
	return err
}

var parts []blob.UploadedPart
for i, chunk := range chunks {
	part, err := uploader.UploadPart(ctx, i+1, chunk)
	if err != nil {
		return err
	}
	parts = append(parts, part.UploadedPart)
}

uploaded, err := uploader.Complete(ctx, parts)
```

Number parts from 1. Every part except the last must be at least 5MB, and all parts should be the same size.

`UploadPartStream` uploads a part from an `io.Reader`.

To finish an upload in another process, save `uploader.Upload()` along with the parts uploaded so far, then call `ResumeMultipartUploader` with the same pathname and options.

## List files

`ListAll` iterates over every file, fetching more pages as you go:

```go
for info, err := range client.ListAll(ctx, &blob.ListAllOptions{Prefix: "reports/"}) {
	if err != nil {
		return err
	}

	log.Println(info.Pathname, info.Size)
}
```

To fetch one page at a time, use `List`, which returns a cursor for the next page.

`List` is also how you list folders, with `Mode: blob.ListModeFolded`.

## Direct client uploads

To let a browser or another client upload a file straight to Vercel Blob, without sending it through your server, create a presigned upload on the server and send it to the client:

```go
upload, err := client.PresignUpload(ctx, "avatars/user-123.png", &blob.PresignOptions{
	AllowedContentTypes: []string{"image/png", "image/webp"},
	MaximumSizeInBytes:  5 << 20, // 5MB
	ExpiresIn:           15 * time.Minute,
})
if err != nil {
	return err
}

// Send upload.Method, upload.URL, and upload.Headers to the client
```

The client must send its upload request with that method, URL, and every one of the headers. The `Authorization` header carries the signed token that authorizes the upload, so the URL on its own isn't enough. Without `ExpiresIn`, the upload stays valid for one hour.

If the client builds its own request, use `CreateClientUploadToken` to get only the signed token.

Both methods need a client created with a read-write token and do not work with OIDC. See [Presigned uploads need a read-write token](#presigned-uploads-need-a-read-write-token).

## Handle errors

Use `errors.Is` to check for common conditions, such as `ErrNotFound`, `ErrAccess`, or `ErrRateLimited`:

```go
result, err := client.Get(ctx, "reports/latest.json", nil)
if errors.Is(err, blob.ErrNotFound) {
	http.NotFound(w, r)
	return
} else if err != nil {
	http.Error(w, err.Error(), http.StatusInternalServerError)
	return
}
```

Every error the service returns is also an `*APIError`, which includes the HTTP status code and, when the service sends one, how long to wait before retrying. Invalid arguments fail before any request is sent, with a `*ValidationError` that names the argument or option at fault.

### Retries

The client retries a request that fails for a transient reason, such as a dropped connection or the service being unavailable, up to 10 times. It waits 100ms before the first retry and doubles the wait up to 2 seconds, with random jitter. Set `VERCEL_BLOB_RETRIES` to change the count, or to `0` to turn retries off.

Downloads, `PutStream` without `Multipart`, and `UploadPartStream` aren't retried, because a stream can only be read once. Neither is a rate-limited request: its error reports the `RetryAfter` delay the service asked for.

## More

The package also copies files (`Copy`), creates folders (`CreateFolder`), and builds download links (`DownloadURL`). See the [API reference](https://pkg.go.dev/github.com/vercel/vercel-go/blob) for these and every option.
