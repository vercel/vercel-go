# SDK design conventions

Rules for modules that wrap a Vercel API in a client, taken from the API shape `blob` settled on. Add a rule when a new module needs one. Examples are from the `blob` package.

## Constructors

- DO reserve `New` for the automatic constructor: one that finds its credentials wherever the code runs, including Functions, builds, daemons, and local development. Blob has none yet, because a Function's credential arrives with its request. `schedules.New` reads the Vercel OIDC token from the environment, which a Function has only where the platform sets `VERCEL_OIDC_TOKEN_FILE`.
- DO name every other constructor for where its credential comes from: `NewFromRequest`, `NewFromToken`, `NewFromEnv`, `NewFromTokenSource`. Taking an `*http.Request` isn't the automatic experience, so that constructor isn't `New`.
- DO return `(*Client, error)` and take the options pointer last. Share `ClientOptions`, and give a constructor its own type only when it needs more, as `NewFromTokenSourceOptions` does.

## Options

- DO NOT use functional options. Operation `Foo` takes `options *FooOptions` as its last argument, so every option is documented in one type.
- DO treat `nil` and an empty `FooOptions` the same way: every default.
- DO declare `FooOptions` even before it has fields, as with `DeleteManyOptions`, so adding one doesn't change the signature.
- DO share an options type between variants with the same policy: `Put` and `PutStream` take `PutOptions`, and `CreateClientUploadToken` and `PresignUpload` take `PresignOptions`.
- DO give a bound helper its options when it is created. `MultipartUploader` takes `MultipartOptions` when created or resumed, and `UploadPart` and `Complete` take none.
- DO make each field's zero value its default. DO NOT use pointers such as `*bool` for optional values. A field with a third state is an enum whose zero constant defers to the service, like `OverwriteDefault`, and undeclared values are rejected.
- DO add a `RemoveFoo bool` next to `Foo` when an update can clear a value, since the zero `Foo` leaves it unchanged, and reject both being set. `schedules.UpdateOptions` has `Jitter` and `RemoveJitter`.
- DO copy the options a client or uploader keeps, including slices, rather than keeping the caller's struct.
- DO name the field at fault as `FooOptions.Field` in a `*ValidationError`, such as `PutOptions.IfMatch`.

## Results

- DO return `(FooResult, error)` by value from an operation that returns data, so a result is never nil.
- DO return only `error` from an operation with nothing to report, such as `Delete`. Add a result type when the API starts returning data.
- DO name a value for what it is when it isn't one operation's response: `Blob`, `BlobInfo`, `UploadedPart`, and the locally signed `ClientUploadToken` and `PresignedUpload`.
- DO share a result between variants whose outputs match (`PutResult`), and use separate ones when the content differs (`GetResult.Data`, `GetStreamResult.Body`).
- DO yield the page's entry type from a listing iterator: `List` returns `ListResult` with `[]BlobInfo`, and `ListAll` returns `iter.Seq2[BlobInfo, error]`.

## Result fields

- DO embed a shared type only for fields that mean the same thing in every result that embeds it. `Blob` holds `URL`, `DownloadURL`, `Pathname`, and `ETag`. `BlobInfo` adds the `Size` and `UploadedAt` that Head and List report. Each result adds its own fields.
- DO NOT include a field the operation never returns. `PutResult` has no stored size, because the upload response doesn't report one.
- DO NOT add a result field `@vercel/blob` lacks for a value the SDK computes and the caller can already get. `PutResult` has no byte count, because the last `OnUploadProgress` event reports the bytes read and `Head` reports the stored size.
- DO match the field names and fallback values `@vercel/blob` uses for the same response, so a field means the same thing in both SDKs: a download with no `Content-Length` reports a `Size` of `0`, as `get` does. Report a missing blob and a `304` as errors, though, as Go callers expect.
- DO map fields explicitly when building one result from another. DO NOT use a struct conversion, which ties the two layouts together.
