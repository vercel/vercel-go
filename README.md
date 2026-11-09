# Vercel Go SDK

This repository contains a Go SDK for interacting with Vercel services. Currently, it provides 3 packages:

- [`github.com/vercel/vercel-go/blob`](/blob/README.md) stores and retrieves objects with Vercel Blob
- [`github.com/vercel/vercel-go/functions`](/functions/README.md) reads deployment metadata and request headers
- [`github.com/vercel/vercel-go/schedules`](/schedules/README.md) reads Vercel Schedules firings inside a schedule command

## Read a schedule firing

A schedule command runs once per firing. `MetadataFromEnv` reads the firing
from the `VERCEL_SCHEDULE_*` environment variables:

```go
metadata, err := schedules.MetadataFromEnv()
if err != nil {
	log.Fatal(err)
}
log.Printf("Running %s, scheduled at %s", metadata.Name, metadata.ScheduledAt)
```

Run by hand, it returns `ErrNotScheduleInvocation`. See the
[schedules package guide](schedules/README.md) for the variables it reads.

## Develop

Install [devenv](https://devenv.sh/getting-started/) and [direnv with its shell hook](https://devenv.sh/integrations/direnv/). Then approve the repository's `.envrc`:

```sh
direnv allow
```

The shell provides Go, `gofmt`, and `gopls`. `devenv.lock` pins the shell inputs.

Run the package tests:

```sh
go test -race ./...
```

Run formatting checks, `go vet`, and race-enabled tests together:

```sh
devenv test
```

Without automatic shell activation, use `direnv exec . go test -race ./...` or enter the shell with `devenv shell`.

Follow [DESIGN.md](DESIGN.md) when adding or changing an API.
