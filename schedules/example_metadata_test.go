package schedules_test

import (
	"errors"
	"log"

	"github.com/vercel/vercel-go/schedules"
)

func reindex(_ schedules.Metadata) error {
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
	err = reindex(run)
	if err != nil {
		log.Fatal(err)
	}
}
