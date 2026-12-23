# Vercel Global Config for Go

`github.com/vercel/vercel-go/globalconfig` reads JSON values from Vercel Global Config. You can share a client across requests and see edits without restarting your application. Reads normally use HTTP; eligible Vercel-managed requests can use a reported local snapshot.

## Install

```sh
go get github.com/vercel/vercel-go/globalconfig
```

The package requires Go 1.25 or newer.

## Connect

Set `GLOBAL_CONFIG` to your connection string. `NewFromEnv` uses `EDGE_CONFIG` only if `GLOBAL_CONFIG` is unset. An explicitly empty value is an error. To supply a connection string directly, use `NewFromConnectionString(connectionString, nil)` instead. Both constructors validate configuration without contacting the service.

Use a native HTTPS URL on `global-config.vercel.com` or `edge-config.vercel.com`, the legacy `edge-config:id=…&token=…` form, or a trusted external HTTPS endpoint. HTTP is limited to localhost and loopback addresses. External URLs keep their path prefix, including a trailing slash. Like the TypeScript SDK, a root endpoint with a query ID produces `//item/...` whether or not you wrote the root slash.

The Go parser rejects ambiguous inputs rather than applying browser URL normalization. These include user information, duplicate credential parameters, dot segments, backslashes and encoded path separators. Item keys are escaped as a single path segment. The client does not follow redirects. It uses a 30-second timeout unless you provide an `HTTPClient` with a positive timeout.

Keep connection strings secret. Use trusted configuration, never a destination supplied by an incoming request. Create one client at startup and share it across goroutines:

```go
client, err := globalconfig.NewFromEnv(nil)
if err != nil {
    return err
}
```

## Read JSON

Pass the caller's context, such as `r.Context()` in an HTTP handler. This example decodes a banner object and distinguishes a missing key from JSON `null`:

```go
result, err := client.Get(ctx, "banner", nil)
if errors.Is(err, globalconfig.ErrNotFound) {
    return "Default banner", nil
}
if err != nil {
    return "", err
}
var banner *struct{ Message string }
if err := json.Unmarshal(result.Data, &banner); err != nil {
    return "", err
}
if banner == nil {
    return "", nil
}
return banner.Message, nil
```

Only serve known, non-sensitive keys to public callers. Don't expose an endpoint that forwards arbitrary keys. With `GLOBAL_CONFIG` set, run `go run ./examples/handler` to serve `synthetic_probe` at `http://localhost:8080/`.

See the [TypeScript comparison fixtures](testdata/README.md) for the pinned revision and regeneration instructions.

- `Get(ctx, key, nil)` returns `Data` as `json.RawMessage`. A blank key counts as missing.
- `Has(ctx, key, nil)` returns `Exists: false` without an error for a missing key. JSON `null` counts as present.
- `GetAll(ctx, keys, nil)` returns an `Items` map of raw JSON. Pass `nil` for all items or `[]string{}` for none. Blank keys are ignored. Missing keys are omitted; keys with null values remain in the map.
- `Digest(ctx, nil)` returns the service's digest string in `Digest`.

Use `errors.As` with `*globalconfig.ValidationError` for invalid input or `*globalconfig.APIError` to inspect `StatusCode`. A store-level 404 or a 401 is not an item miss. A 401 can also indicate a nonexistent store. Check errors before using results.

## Caching and consistency

Without managed snapshot integration, production reads contact the service even on a warm cache hit. The client can send a cached ETag with a GET and reuse the response body on HTTP 304. `Has` uses HEAD and has no stale response fallback.

By default, a cached GET can serve stale data for up to a week on transport failure or HTTP 500, 502, 503 or 504. Set `ClientOptions.StaleIfError` to a positive whole number of seconds (for example, `30 * time.Second`) to change the window, or a negative duration to disable it. Zero selects the default. Unlike the TypeScript client, empty options preserve defaults and the client checks elapsed age. Failed attempts don't extend the window. Cancellation, caller deadlines, malformed JSON, authorization failures and misses don't trigger fallback.

In `NODE_ENV=development`, the first ordinary read loads all items into a development snapshot. If that response lacks a digest header, `Digest` returns an empty string for the snapshot rather than TypeScript's `null`. A direct `/digest` response must still be a JSON string. Later reads can return the previous snapshot while one background refresh runs. Reads trigger refreshes; there is no polling. Set `ClientOptions.DisableDevelopmentCache` or `GLOBAL_CONFIG_DISABLE_DEVELOPMENT_SWR=1` to disable it. The legacy `EDGE_CONFIG_DISABLE_DEVELOPMENT_SWR` applies only when the primary variable is unset.

Pass `&globalconfig.ReadOptions{ConsistentRead: true}` as the last argument to any read to bypass both snapshots and request a consistent read from the service. Conditional GETs and stale fallback still apply. Disable stale fallback separately if an outage should surface as an error.

## Managed snapshots in a plain Go handler

For an eligible native deployment binding, construct the client with `NewFromEnv` and wrap the **outermost** handler with `functions.Handler`, before any middleware that reads Global Config. Pass the wrapped request's `r.Context()` to each read. See the [compiling, runnable example](examples/managed/handler_test.go); its local mock intentionally exercises HTTP fallback. The [standalone HTTP example](examples/handler) does not require this integration.

```go
client, err := globalconfig.NewFromEnv(nil)
if err != nil {
    return err
}
mux := http.NewServeMux()
mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
    result, err := client.Get(r.Context(), "synthetic_probe", nil)
    if err != nil {
        http.Error(w, "configuration unavailable", http.StatusBadGateway)
        return
    }
    w.Header().Set("Content-Type", "application/json")
    _, _ = w.Write(result.Data)
})
server := &http.Server{Addr: ":8080", Handler: functions.Handler(mux), ReadHeaderTimeout: 5 * time.Second}
return server.ListenAndServe()
```

Import `github.com/vercel/vercel-go/functions` as well as `globalconfig`, `net/http`, and `time`. No framework middleware is installed automatically. Use this integration only where Vercel controls ingress and supplies trusted invocation, owner and version metadata: the wrapper alone cannot authenticate request headers. A supported runtime and working reporting connection are required. Explicit connection-string clients, custom endpoints, missing or mismatched metadata, flags-purpose snapshots and unsupported hosts use the HTTP path instead. Development SWR remains separate. Local snapshot startup depends on a valid seed being available; it is not guaranteed by this SDK.

A warm snapshot at or above the advertised version needs no HTTP request. For a positive version gap under 10,000 milliseconds the old snapshot is returned and a refresh starts in the background; at or above that gap the read waits for the shared refresh. This is a *version difference*, not an age or freshness guarantee. A cold miss starts a background refresh and serves that read via HTTP. A transient refresh failure retains a known-good snapshot; a rejected binding falls back to HTTP. Refreshes use HTTP and can be coalesced; there is no polling. Missing values served from snapshots are still reads. Empty-input short circuits do not request or report a read.

Each snapshot-served operation submits one usage metric over the runtime connection, including missing keys and stale results; refreshes and HTTP reads do not submit snapshot metrics. If reporting is unavailable before a read, the SDK falls back to HTTP. If a write fails after a snapshot read, the result is retained without retrying the read, and the broken connection is disabled for subsequent reads. A successful socket write does not prove downstream ingestion or billing attribution. Runtime support and accounting require separate validation before public rollout.

See [sanitized two-host verification](testdata/MANAGED_VERIFICATION.md) for an authorized live check, and [benchmark instructions](testdata/MANAGED_VERIFICATION.md#local-benchmark) for the local simulation.
