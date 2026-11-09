// Package schedules reads Vercel Schedules firings.
//
// A schedule command runs once per firing, and the platform passes the
// firing's metadata to it in VERCEL_SCHEDULE_* environment variables.
// MetadataFromEnv reads them into a Metadata.
package schedules
