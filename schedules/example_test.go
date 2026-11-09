package schedules_test

import (
	"errors"
	"fmt"

	"github.com/vercel/vercel-go/schedules"
)

func ExampleMetadataFromEnv() {
	metadata, err := schedules.MetadataFromEnv()
	if errors.Is(err, schedules.ErrNotScheduleInvocation) {
		fmt.Println("run by hand")
		return
	}
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println(metadata.Name, metadata.ScheduledAt)
	// Output: run by hand
}

func ExampleMetadataFrom() {
	metadata, err := schedules.MetadataFrom(map[string]string{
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
	fmt.Println(metadata.Name, metadata.ScheduledAt, metadata.Expression)
	// Output: reindex 2026-09-02 03:00:00 +0000 UTC 0 3 * * *
}
