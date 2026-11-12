# Vercel Schedules for Go

`github.com/vercel/vercel-go/schedules` manages [Vercel Schedules](https://vercel.com/docs/schedules) and reads the details of a run inside a schedule command: which schedule started it, the run's execution ID, and when it was scheduled.  
It's the Go counterpart of `ScheduleMetadata` in the JavaScript [`@vercel/schedules`](https://vercel.com/docs/schedules/sdk) package.

```sh
go get github.com/vercel/vercel-go/schedules
```

## Manage schedules

`Client` creates and manages schedules that send each firing to a Vercel Queue
topic. `New` authenticates with the project's Vercel OIDC token, so it needs no
configuration:

```go
client, err := schedules.New(nil)
if err != nil {
	log.Fatal(err)
}

// Every day at 03:00 in Los Angeles
_, err = client.Create(ctx, "cleanup", schedules.Expression{Cron: "0 3 * * *"}, "scheduled-cleanup", &schedules.CreateOptions{
	Timezone: "America/Los_Angeles",
})

// Once, in an hour. A time with seconds rounds up to the next minute.
_, err = client.Create(ctx, "follow-up", schedules.Expression{At: time.Now().Add(time.Hour)}, "send-report", nil)
```

`New` reads the token from the file `VERCEL_OIDC_TOKEN_FILE` names, or from
`VERCEL_OIDC_TOKEN`. Vercel sets one of them in a schedule command, a daemon,
and a build. Locally, run `vercel env pull` first. Under `vercel dev`, the
client uses the local Schedules API and its token.

A Vercel Function gets its token with each request instead. Unless
`VERCEL_OIDC_TOKEN_FILE` is set there, create a client for each request with
`NewFromRequest`:

```go
func handler(w http.ResponseWriter, r *http.Request) {
	client, err := schedules.NewFromRequest(r, nil)
	// ...
}
```

`ClientOptions.Token` replaces the OIDC token with a fixed bearer token, which
is useful in tests.

| Method    | Does                                                    |
| --------- | ------------------------------------------------------- |
| `Create`  | Creates a schedule. A taken name fails with `ErrAlreadyExists`. |
| `Get`     | Returns a schedule. A missing one fails with `ErrNotFound`. |
| `List`    | Returns one page of schedules.                          |
| `ListAll` | Iterates every schedule, following the cursor.          |
| `Update`  | Changes the fields its options set.                     |
| `Enable`  | Resumes a schedule, optionally only until a time.       |
| `Disable` | Pauses a schedule.                                      |
| `Invoke`  | Fires a schedule now.                                   |
| `Delete`  | Deletes a schedule.                                     |

Every method takes the schedule's namespace in its options, and uses the
`default` namespace without one. A rejected request returns an `*APIError` with
the API's error `Code`.

## Run a Go program on a schedule

A schedule with `run` builds an image from the Dockerfile at `entrypoint`, using `root` as the build context. Each time the schedule fires, Vercel runs the command in that image:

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
