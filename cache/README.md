# Vercel Runtime Cache for Go

`github.com/vercel/vercel-go/cache` reads and writes JSON values in [Vercel Runtime Cache](https://vercel.com/docs/runtime-cache) from Go.

Runtime Cache is a regional key-value cache shared by the Vercel Functions, Routing Middleware, and builds of a project. Use it for data that is expensive to produce and that you can produce again: responses from other APIs, results of database queries that don't change often, or computations you want to reuse across requests. You control how long entries stay fresh with TTLs and tags.

Runtime Cache is not durable storage. Each region has its own cache, an entry can be at most 2 MB, and entries can be evicted before their TTL when the cache reaches its storage limit. Treat every read as a possible miss, and keep data that must not be lost in a database or in [Vercel Blob](../blob).

## Install

```sh
go get github.com/vercel/vercel-go/cache
```

The package requires Go 1.25 or newer.

## Read and write

Create a client once for the process; it can be shared by goroutines:

```go
client, err := cache.New(&cache.ClientOptions{Namespace: "products"})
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

- `Get` returns `ErrNotFound` for a missing or stale entry; a cached JSON `null` is a hit.
    - In the response struct, `Data` is `json.RawMessage`: unmarshal it into your application's type.
- `Set` accepts any JSON-marshalable value.
    - The option `TTLSeconds` sets the revalidation interval, zero uses the service default.
    - The option `Name` is an optional display name for cache observability. When empty, no display name is sent. Set it to the original key if you want that label.

```go
err := client.Delete(ctx, "product:123", nil)
// Or expire entries matching any tag, including entries in other namespaces:
err = client.ExpireTag(ctx, []string{"catalog", "inventory"}, nil)
```

Tag expiration success means the server accepted the request, not that global propagation has completed. Tags cannot be empty, contain commas or control characters, or have surrounding whitespace.

## Namespaces

Use `ClientOptions.Namespace` to keep the keys of different parts of your application apart. For example, `product:123` in a client with `Namespace: "products"` and `product:123` in a client with `Namespace: "search"` are different entries.

Entries are shared with the JavaScript (`getCache` in `@vercel/functions`) and Python (`vercel-cache`) SDKs: a client in either language with the same `namespace` reads and writes the same entries as a Go client.

A namespace is a naming convention, not an access-control boundary. Tags are shared across namespaces, so expiring a tag can affect entries in multiple namespaces.

## Errors and timeouts

Use `errors.Is(err, cache.ErrNotFound)` for cache misses and `errors.As` with `*cache.APIError` or `*cache.ValidationError` for HTTP status and input errors. Operations return service failures to the caller.

The default request timeout is 500 milliseconds, including response-body reads. To change the default value you can:

- Set `ClientOptions.Timeout` when you create the client - applies to each request of that client individually.
- Set a number of milliseconds in the environmental variable `RUNTIME_CACHE_TIMEOUT` - overrides the default timeout for all clients that don't set `ClientOptions.Timeout`.
