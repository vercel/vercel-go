# Vercel Schedules for Go

`github.com/vercel/vercel-go/schedules` reads the details of a [Vercel Schedules](https://vercel.com/docs/schedules) run inside a schedule command: which schedule started it, the run's execution ID, and when it was scheduled.  
It's the Go counterpart of `ScheduleMetadata` in the JavaScript [`@vercel/schedules`](https://vercel.com/docs/schedules/sdk) package.

See the [reference on pkg.go.dev](https://pkg.go.dev/github.com/vercel/vercel-go/schedules) for the full API documentation.

## Install

```sh
go get github.com/vercel/vercel-go/schedules
```

The package requires Go 1.25 or newer.

```go
import "github.com/vercel/vercel-go/schedules"
```

## Run a Go program on a schedule

A schedule with `run` builds an image from the Dockerfile at `entrypoint`, using `root` as the build context. Each time the schedule runs, Vercel runs the command in that image:

```json
{
  "schedules": {
    "reindex": {
      "schedule": "0 3 * * *",
      "root": "jobs",
      "entrypoint": "Dockerfile",
      "run": ["/usr/local/bin/reindex"]
    }
  }
}
```

The Dockerfile builds the program and puts it at the command's path:

```dockerfile
FROM golang:1.25 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /reindex ./cmd/reindex

FROM gcr.io/distroless/static-debian12
COPY --from=build /reindex /usr/local/bin/reindex
```

## Read the run

Vercel passes the run's details to the command in `VERCEL_SCHEDULE_*` environment variables. `MetadataFromEnv` reads them:

```go
package main

import (
	"errors"
	"log"

	"github.com/vercel/vercel-go/schedules"
)

func main() {
	run, err := schedules.MetadataFromEnv()
	if errors.Is(err, schedules.ErrNotScheduledRun) {
		log.Fatal("start this command from a schedule")
	}
	if err != nil {
		log.Fatal(err)
	}

	log.Printf("Running %s, scheduled at %s", run.Name, run.ScheduledAt)
	err = reindex(run)
	if err != nil {
		log.Fatal(err)
	}
}
```

- A non-zero exit status, such as from `log.Fatal`, marks the run as failed. Vercel doesn't retry failed runs.
- A run can be delivered more than once. `ExecutionID` is the same for every delivery of a run, so use it to skip work you already did.
- `ScheduledAt` is when the run was scheduled. It doesn't include jitter, so the run can start later.

When you run the command by hand, the variables aren't set, and `MetadataFromEnv` returns `ErrNotScheduledRun`. When only some of them are set or a value is invalid, it returns a different error.

| Variable | `Metadata` field |
| --- | --- |
| `VERCEL_SCHEDULE_ID` | `ScheduleID` |
| `VERCEL_SCHEDULE_EXECUTION_ID` | `ExecutionID` |
| `VERCEL_SCHEDULE_NAME` | `Name` |
| `VERCEL_SCHEDULE_NAMESPACE` | `Namespace` |
| `VERCEL_SCHEDULE_SCHEDULED_AT` | `ScheduledAt` |
| `VERCEL_SCHEDULE_SOURCE` | `Source` |
| `VERCEL_SCHEDULE_EXPRESSION` | `Expression` |

## Test your code

`MetadataFromEnv` reads the process environment each time you call it, so `t.Setenv` works in tests.

`t.Setenv` can't be used in parallel tests. For those, have your code take a `Metadata`, and build one in the test:

```go
err := reindex(schedules.Metadata{
	ExecutionID: "execution-id",
	Name:        "reindex",
	ScheduledAt: time.Date(2026, 9, 2, 3, 0, 0, 0, time.UTC),
})
```
