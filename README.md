# Vercel Go SDK

> [!NOTE]
> The Vercel Go SDK is still under development. Future releases may include breaking changes.

This repository contains a Go SDK for interacting with Vercel services. Currently, it provides these packages:

- [`github.com/vercel/vercel-go/blob`](/blob/README.md) stores and retrieves objects with Vercel Blob
- [`github.com/vercel/vercel-go/cache`](/cache/README.md) reads and writes JSON values in Vercel Runtime Cache
- [`github.com/vercel/vercel-go/functions`](/functions/README.md) reads deployment metadata and request headers, and keeps invocations active for background work
- [`github.com/vercel/vercel-go/oidc`](/oidc/README.md) returns the Vercel OIDC token of the running workload
- [`github.com/vercel/vercel-go/queue`](/queue/README.md) publishes and consumes messages with Vercel Queues
- [`github.com/vercel/vercel-go/schedules`](/schedules/README.md) reads the details of a Vercel Schedules run inside a schedule command

## Develop

Install [devenv](https://devenv.sh/getting-started/) and [direnv with its shell hook](https://devenv.sh/integrations/direnv/). Then approve the repository's `.envrc`:

```sh
direnv allow
```

The shell provides Go, `gofmt`, and `gopls`. `devenv.lock` pins the shell inputs.

Each package is a separate Go module. To run the race-enabled tests for one package, enter its directory first:

```sh
cd queue
go test -race ./...
```

Run formatting checks, `go vet`, and race-enabled tests together:

```sh
devenv test
```

Without automatic shell activation, use `direnv exec . go test -race ./...` or enter the shell with `devenv shell`.

Follow [DESIGN.md](DESIGN.md) when adding or changing an API.
