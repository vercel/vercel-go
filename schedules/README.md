# Vercel Schedules for Go

`github.com/vercel/vercel-go/schedules` reads the details of a [Vercel Schedules](https://vercel.com/docs/schedules) run inside a schedule command: which schedule started it, the run's execution ID, and when it was scheduled.  
It's the Go counterpart of `ScheduleMetadata` in the JavaScript [`@vercel/schedules`](https://vercel.com/docs/schedules/sdk) package.

```sh
go get github.com/vercel/vercel-go/schedules
```

## Run a Go program on a schedule

A schedule with a `command` builds an image from the Dockerfile at `entrypoint`, using `root` as the build context. Each time the schedule fires, Vercel runs the command in that image:

```json
{
  "schedules": {
    "reindex": {
      "schedule": "0 3 * * *",
      "root": "jobs",
      "entrypoint": "Dockerfile",
      "command": ["/usr/local/bin/reindex"]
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
	err = reindex(run.ExecutionID)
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

`MetadataFromEnv` reads the process environment each time you call it, so `t.Setenv` works in tests. `t.Setenv` can't be used in parallel tests, though. For those, pass a `Metadata` to the code under test and build it from a map with `MetadataFrom`:

```go
run, err := schedules.MetadataFrom(map[string]string{
	"VERCEL_SCHEDULE_ID":           "schedule-id",
	"VERCEL_SCHEDULE_EXECUTION_ID": "execution-id",
	"VERCEL_SCHEDULE_NAME":         "reindex",
	"VERCEL_SCHEDULE_NAMESPACE":    "default",
	"VERCEL_SCHEDULE_SCHEDULED_AT": "2026-09-02T03:00:00.000Z",
	"VERCEL_SCHEDULE_SOURCE":       "static",
	"VERCEL_SCHEDULE_EXPRESSION":   "0 3 * * *",
})
```

`MetadataFrom` requires the same variables as `MetadataFromEnv`.
