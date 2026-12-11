// Package schedules reads Vercel Schedules runs.
//
// A schedule command runs once per scheduled run, and the platform passes the
// run's details to it in VERCEL_SCHEDULE_* environment variables.
// MetadataFromEnv reads them into a Metadata.
package schedules
