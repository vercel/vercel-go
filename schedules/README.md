# Vercel Schedules for Go

Go SDK for [Vercel Schedules](https://vercel.com/docs/schedules).

```sh
go get github.com/vercel/vercel-go/schedules
```

## Read the firing in a schedule command

A schedule with a `command` builds the image from the Dockerfile in `root`, and
runs the command once per firing:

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

The firing's metadata is in `VERCEL_SCHEDULE_*` environment variables.
`MetadataFromEnv` reads them:

```go
package main

import (
	"log"

	"github.com/vercel/vercel-go/schedules"
)

func main() {
	metadata, err := schedules.MetadataFromEnv()
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("Running %s, scheduled at %s", metadata.Name, metadata.ScheduledAt)
}
```

A non-zero exit status marks the firing as failed. Failed firings are not
retried.

Run by hand, without the variables, `MetadataFromEnv` returns
`ErrNotScheduleInvocation`. Check for it with `errors.Is`. The package is
optional here: `os.Getenv("VERCEL_SCHEDULE_NAME")` works too.

`MetadataFrom` reads the same variables from a `map[string]string` instead of
the process environment, which is useful in tests.

| Variable                       | `Metadata` field                    |
| ------------------------------ | ----------------------------------- |
| `VERCEL_SCHEDULE_ID`           | `ScheduleID`                        |
| `VERCEL_SCHEDULE_EXECUTION_ID` | `ExecutionID`                       |
| `VERCEL_SCHEDULE_NAME`         | `Name`                              |
| `VERCEL_SCHEDULE_NAMESPACE`    | `Namespace`                         |
| `VERCEL_SCHEDULE_SCHEDULED_AT` | `ScheduledAt`, as a UTC `time.Time` |
| `VERCEL_SCHEDULE_SOURCE`       | `Source`                            |
| `VERCEL_SCHEDULE_EXPRESSION`   | `Expression`                        |
