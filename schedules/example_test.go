package schedules_test

import (
	"errors"
	"fmt"
	"log"

	"github.com/vercel/vercel-go/schedules"
)

func reindex(_ string) error {
	return nil
}

// A schedule command reads its run, then does the work. Exiting with a
// non-zero status, as log.Fatal does, marks the run as failed.
//
//nolint:testableexamples // Running this example requires a schedule to start the process
func ExampleMetadataFromEnv() {
	run, err := schedules.MetadataFromEnv()
	if errors.Is(err, schedules.ErrNotScheduledRun) {
		log.Fatal("start this command from a schedule")
	}
	if err != nil {
		log.Fatal(err)
	}

	log.Printf("Running %s, scheduled at %s", run.Name, run.ScheduledAt)
	// A run can be delivered more than once, so skip work already done for
	// this execution ID.
	err = reindex(run.ExecutionID)
	if err != nil {
		log.Fatal(err)
	}
}

func ExampleMetadataFrom() {
	run, err := schedules.MetadataFrom(map[string]string{
		"VERCEL_SCHEDULE_ID":           "schedule-id",
		"VERCEL_SCHEDULE_EXECUTION_ID": "execution-id",
		"VERCEL_SCHEDULE_NAME":         "reindex",
		"VERCEL_SCHEDULE_NAMESPACE":    "default",
		"VERCEL_SCHEDULE_SCHEDULED_AT": "2026-09-02T03:00:00.000Z",
		"VERCEL_SCHEDULE_SOURCE":       "static",
		"VERCEL_SCHEDULE_EXPRESSION":   "0 3 * * *",
	})
	if err != nil {
		panic(err)
	}
	fmt.Println(run.Name, run.ScheduledAt, run.Expression)
	// Output: reindex 2026-09-02 03:00:00 +0000 UTC 0 3 * * *
}
