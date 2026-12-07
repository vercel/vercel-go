# Vercel Runtime Cache for Go

`github.com/vercel/vercel-go/cache` reads and writes JSON values in Vercel Runtime Cache. Requires Go 1.25 or newer.

```sh
go get github.com/vercel/vercel-go/cache
```

## Configuration

`NewFromEnv` reads the configuration supplied by your runtime:

- `RUNTIME_CACHE_ENDPOINT`: the Runtime Cache endpoint URL.
- `RUNTIME_CACHE_HEADERS`: a JSON object of HTTP headers. Use an empty object (`{}`) when the platform supplies authentication on outbound requests; otherwise use the headers supplied for your endpoint.

Runtime Cache must be enabled and configured for your runtime. Installing this package does not enable it for an existing deployment; Functions and Daemons have separate availability. Missing or invalid configuration returns an error. For local development, provide the endpoint and headers of a compatible cache server.

## Read and write

Create a client once for the process; it can be shared by goroutines:

```go
client, err := cache.NewFromEnv(&cache.ClientOptions{Namespace: "products"})
if err != nil {
    return err
}

err = client.Set(ctx, "product:123", map[string]any{"name": "Notebook"}, &cache.SetOptions{
    TTLSeconds: 60,
    Tags:       []string{"catalog"},
    Name:       "Product 123",
})
if err != nil {
    return err
}

result, err := client.Get(ctx, "product:123", nil)
if errors.Is(err, cache.ErrNotFound) {
    // Fetch the value from the source of truth.
    return nil
}
if err != nil {
    return err
}
var product struct { Name string `json:"name"` }
if err := json.Unmarshal(result.Data, &product); err != nil {
    return err
}
```

Import `github.com/vercel/vercel-go/cache`, `errors`, and `encoding/json` for this example. `ctx` is the caller's `context.Context`.

`Get` returns `ErrNotFound` for a missing or stale entry. A cached JSON `null` is a hit. `Data` is `json.RawMessage`; unmarshal it into your application's type. `Set` accepts any JSON-marshalable value. `TTLSeconds` sets the revalidation interval; zero uses the service default. `Name` is an optional display name for cache observability. When empty, no display name is sent; set it to the original key if you want that label.

```go
err := client.Delete(ctx, "product:123", nil)
// Or expire entries matching any tag, including entries in other namespaces:
err = client.ExpireTag(ctx, []string{"catalog", "inventory"}, nil)
```

Tag expiration success means the server accepted the request, not that global propagation has completed. Tags cannot be empty, contain commas or control characters, or have surrounding whitespace. Service limits and eviction policy still apply: Runtime Cache is not durable storage.

## Keys and namespaces

Keys are stored as the hex SHA-256 of their UTF-8 bytes, prefixed by the namespace and separator when a namespace is set. To share entries with another client, use the same namespace, separator, and hash. Set `ClientOptions.KeyHashFunction` to use a different hash.

Use `ClientOptions.Namespace` to prefix keys used by different parts of your application. This is a naming convention, not an access-control boundary. Tags are shared across namespaces, so expiring a tag can affect entries in multiple namespaces.

## Errors and timeouts

Use `errors.Is(err, cache.ErrNotFound)` for cache misses and `errors.As` with `*cache.APIError` or `*cache.ValidationError` for HTTP status and input errors. Operations return service failures to the caller.

The default request timeout is 500 milliseconds, including response-body reads. Set `ClientOptions.Timeout` to override it, or set `RUNTIME_CACHE_TIMEOUT` to a positive integer in milliseconds. A caller's earlier context deadline still applies.

Clients capture configuration at construction and can be shared by goroutines. Create a new client if the runtime configuration changes.
