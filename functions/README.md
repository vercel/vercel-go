# Vercel Functions helpers for Go

`github.com/vercel/vercel-go/functions` reads what Vercel tells your Go code about a deployment and each request: the system environment variables, and the client's IP address and location. It also keeps a function's invocation active while background work finishes after the response.  
It's the Go counterpart of `getEnv`, `ipAddress`, `geolocation`, and `waitUntil` in the JavaScript [`@vercel/functions`](https://vercel.com/docs/functions/functions-api-reference/vercel-functions-package) package.

See the [reference on pkg.go.dev](https://pkg.go.dev/github.com/vercel/vercel-go/functions) for the full API documentation.

## Install

```sh
go get github.com/vercel/vercel-go/functions
```

The package requires Go 1.25 or newer.

```go
import "github.com/vercel/vercel-go/functions"
```

## Read deployment details

`GetEnv` returns Vercel's [system environment variables](https://vercel.com/docs/environment-variables/system-environment-variables) as an `Env` struct:

```go
env := functions.GetEnv()

log.Printf("%s deployment %s running in %s, commit %s", env.DeploymentEnv, env.DeploymentID, env.Region, env.GitCommitSHA)
```

- `DeploymentEnv` is `production`, `preview`, or `development`
- `Region` is the region your function runs in, such as `iad1`
- The URL fields hold a domain name without the `https://` scheme

Every field is a string, flags included: `Vercel` is `"1"`, not `true`. A variable that isn't set reads as an empty string. Some variables exist only during builds or only at runtime, so `CI` is empty in a running function, and `Region` is empty during a build.

If every field is empty on Vercel, check that _Enable access to System Environment Variables_ is selected in your project's Environment Variables settings.

**Never log or return the whole `Env`.** It includes `AutomationBypassSecret`, which lets anyone who has it get past your project's Deployment Protection. Pick the fields you need, as in the example above.

## Read the client's location

`Geolocation` reads the location headers that Vercel adds to each request:

```go
func handler(w http.ResponseWriter, r *http.Request) {
	geo, err := functions.Geolocation(r.Header)
	if err != nil {
		http.Error(w, "invalid location header", http.StatusBadRequest)
		return
	}

	fmt.Fprintf(w, "Hello, visitor from %s %s", geo.City, geo.Flag)
}
```

- `Country` is a two-letter code such as `US`, and `Flag` is that country's flag emoji
- `CountryRegion` is the subdivision part of the ISO 3166-2 code, such as `NY`
- `Latitude` and `Longitude` are strings, parse them with `strconv.ParseFloat` when you need numbers
- `Region` is the Vercel region that received the request. Note: this can differ from `Env.Region`, which is the region where your function runs.

A field is empty when Vercel didn't send its header. Requests that don't come through Vercel, such as in local development, have none of these headers, so every field is empty except `Region`, which is `dev1`.

## Read the client's IP address

`IPAddress` returns the client's IP address from the `X-Real-Ip` header that Vercel sets:

```go
ip := functions.IPAddress(r.Header)
```

When the header is missing, for example in local development, `IPAddress` returns an empty string. It never falls back to `r.RemoteAddr` or other headers (including `X-Forwarded-For`).

## Trust the headers only on Vercel

`Geolocation` and `IPAddress` read request headers, and they can't tell who set them. If clients can reach your server without going through Vercel, for example when you run the same code on your own infrastructure, they can send these headers with any value.

Before you use these values for access control or rate limiting, make sure that clients can't send or override these headers on the way to your code.

## Read headers from a context

Code below your HTTP handler often receives a `context.Context` but not the request. `r.Context()` doesn't carry the request headers, so store them in the context with `WithHeaders` at your HTTP boundary:

```go
func withHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := functions.WithHeaders(r.Context(), r.Header)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}
```

Then call `Headers` wherever you have the context:

```go
func clientCountry(ctx context.Context) (string, error) {
	geo, err := functions.Geolocation(functions.Headers(ctx))
	if err != nil {
		return "", err
	}

	return geo.Country, nil
}
```

`WithHeaders` stores a copy of the headers, and `Headers` returns a new copy on every call, so changing one copy never affects another.

When the context has no headers, `Headers` returns nil, which `Geolocation` and `IPAddress` treat like a request without Vercel's headers.

## Keep working after the response

Vercel can stop a function's invocation as soon as it has sent the response. `WaitUntil` schedules work that keeps the invocation active until the work returns, such as sending analytics or warming a cache. First wrap your server's handler with `Handler`, so each request knows which invocation it belongs to:

```go
server := &http.Server{
	Addr:              ":" + port,
	Handler:           functions.Handler(mux),
	ReadHeaderTimeout: 10 * time.Second,
}
```

Then call `WaitUntil` from a handler with the request's context:

```go
func handler(w http.ResponseWriter, r *http.Request) {
	functions.WaitUntil(r.Context(), func(ctx context.Context) {
		if err := recordVisit(ctx); err != nil {
			log.Printf("record visit: %v", err)
		}
	})

	fmt.Fprintln(w, "Hello!")
}
```

`WaitUntil` returns right away and runs the task in its own goroutine.

- The task's context keeps the values of the context you passed, but it isn't canceled when the request ends. It's canceled when the task returns.
- When the work schedules more work, pass it the task's context, as in `functions.WaitUntil(ctx, next)`. The invocation stays active until all of it returns.
- A panic in a task is logged with its stack trace and doesn't stop your server.
- Pass the context of a request that `Handler` wrapped. Code below your handler can take it as an argument, like any context.

Vercel still stops the invocation at its maximum duration, whether or not your tasks are done. `Deadline` reports that time. The task's context expires one second earlier, so a task that stops when `ctx` is done still finishes in time. For long work, check how much time is left before you start:

```go
if deadline, ok := functions.Deadline(ctx); ok && time.Until(deadline) < time.Minute {
	log.Print("skipping the sync, less than a minute left")
	return
}
```

`Handler` also removes the internal headers it reads, which identify the invocation and its deadline, so your handlers don't see them. It doesn't change any other request header or the request's context cancellation, and it passes the `http.ResponseWriter` through as is. On Vercel, it adds an internal response header that Vercel removes before the response reaches the client.

In local development, and anywhere else Vercel isn't keeping invocations active, `Handler` and `WaitUntil` still work: tasks run in goroutines and nothing waits for them. `Deadline` reports false there, even if a request carries Vercel's deadline header, so clients can't set it. Calling `WaitUntil` with a plain context, or after the invocation has ended, behaves the same way. A nil task does nothing.

## Global Config read integration

Code integrating a local Global Config snapshot can use `WithGlobalConfigRead`
to attribute each served read. Wrap the server's outermost handler with
`functions.Handler(mux)` and pass its request context; `WithHeaders` alone does
not establish an invocation. This integration is not installed automatically by
frameworks. When the platform metadata, a matching config version or the IPC
connection is unavailable, the callback is not called and the caller can use
its ordinary HTTP path.

The callback is scoped to the read. Return a nonempty digest when the snapshot
served it, including a missing item; otherwise return an empty digest to decline.
A read that has been served must not be retried when reporting fails: the write
may already have been dispatched. A successful socket write is not an ingestion
acknowledgment. The callback must establish that the native deployment credential
and owner authorize the config and must exclude flags-purpose snapshots. Handler
captures metadata but does not authenticate headers; only trust these headers
where Vercel controls ingress. This API does not itself load snapshots or change
ordinary HTTP reads.

## Test your code

`GetEnv` reads the process environment each time you call it, so `t.Setenv` works in tests. `t.Setenv` can't be used in parallel tests, though. For those, pass an `Env` to the code under test and build it from a map with `EnvFrom`:

```go
env := functions.EnvFrom(map[string]string{
	"VERCEL_ENV":    "preview",
	"VERCEL_REGION": "iad1",
})
```

To fake Vercel's request headers, set them on a test request with `Header.Set`:

```go
r := httptest.NewRequest(http.MethodGet, "/", nil)
r.Header.Set("X-Real-IP", "192.0.2.1")
r.Header.Set("X-Vercel-IP-Country", "BR")
r.Header.Set("X-Vercel-IP-City", "S%C3%A3o%20Paulo")
```

`Set` and `Add` store header names in the canonical form that Go's HTTP server uses. Names in a map literal, such as `http.Header{"x-real-ip": {"192.0.2.1"}}`, are stored as written, and the helpers won't find them.  
Percent-encode the city, as Vercel does. Vercel's [request headers reference](https://vercel.com/docs/headers/request-headers) lists every header and its format.
