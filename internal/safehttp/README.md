# safehttp

`github.com/vercel/vercel-go/internal/safehttp` is for SDK packages in this repository that send requests to user-selected URLs. It requires Go 1.25+ and uses only the standard library in production.

```go
func fetch(ctx context.Context, rawURL string) ([]byte, error) {
    req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
    if err != nil {
        return nil, err
    }
    resp, err := safehttp.Do(req)
    if err != nil {
        return nil, err
    }
    defer resp.Body.Close()
    if resp.StatusCode != http.StatusOK {
        return nil, fmt.Errorf("unexpected status: %d", resp.StatusCode)
    }
    data, err := io.ReadAll(resp.Body)
    if err != nil {
        return nil, err // Discard partial data, including on ErrResponseTooLarge.
    }
    return data, nil
}
```

`Do` reuses a default client. `NewClient(nil)` and zero options give the same defaults with independent pools. Construct once and reuse concurrently; options, including the host list, are snapshotted.

```go
client := safehttp.NewClient(&safehttp.ClientOptions{
    Timeout:          3 * time.Second,
    MaxResponseBytes: 1 << 20,
    DisableRedirects: true,
    AllowedHosts:     []string{"assets.example.com"},
})
```

- `Timeout` defaults to 10 seconds including redirects and body reads. An earlier request deadline wins.
- `MaxResponseBytes` defaults to 10 MiB per response after automatic decompression. Read to EOF to detect overflow. Non-2xx statuses are normal responses. Close every returned successful response body, including redirects you handle yourself.
- `MaxRedirects` defaults to five transitions. `DisableRedirects` takes precedence and returns the first response. Negative numeric options or any malformed host make every request fail with `ErrInvalidOptions`.
- `AllowedHosts` defaults to `nil` (all public hosts); an empty non-nil slice denies all. Use bare ASCII DNS names (punycode for IDNs) or unbracketed IPs, without ports, wildcards or schemes. DNS names include all subdomains, ignoring case and one final dot. IPs match exactly after normalization. A suffix is **not** an origin or proof of ownership.

## Security boundary

The application must authorize the initial recipient, method, headers, body and any replay. Build a fresh request, never forward an inbound request wholesale, and control the context and client configuration. Public addresses are not trustworthy. Enforce network egress policy separately, especially where routing or address translation can reach private services.

Only absolute HTTP(S) URLs to ordinary public unicast addresses are permitted. Every hop, even on a pooled connection, requires all DNS answers to pass. New connections use those validated addresses. HTTPS uses system trust; environment proxies are not used. The URL sets the wire host. Only `Accept`, `Content-Type` and `User-Agent` pass through, plus `Authorization` on HTTPS with an explicit matching host list. Cookies, `Referer` and custom headers are filtered. Go manages framing and compression.

301/302/303 drop the body and use GET (HEAD stays HEAD). 307/308 preserve method and body; if the initial request has a nonempty body without `GetBody`, Go returns the redirect instead of following it, even if an earlier redirect discarded the body. Cross-origin body replay and HTTPS downgrades are blocked. Authorization is stripped permanently on origin change, including a port change. Disable redirects if the application must approve each recipient.

`net/http` rejects server requests with a nonempty `RequestURI` before package policy runs, so that error does not wrap `ErrBlocked`. Even with redirects disabled, Go may parse `Location` and call `GetBody` for a 307 or 308 before consulting the redirect policy. Either operation can return an error instead of the first response. No follow-up request is sent.

Use SDKs only if they tolerate filtering and limits and preserve the client configuration. Replacing the transport, redirect policy or other configuration is outside the guarantee.

Use `errors.Is` for `ErrBlocked`, `ErrInvalidOptions`, `ErrInvalidRedirect`, `ErrTooManyRedirects`, `ErrResponseTooLarge` and context errors. Inspect wrapped network errors with `errors.As`. Errors may contain URLs or network details: redact diagnostics and return uniform public errors.
