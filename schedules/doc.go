// Package schedules manages Vercel Schedules and reads their runs.
//
// Client creates, lists, updates, enables, disables, invokes, and deletes
// schedules through the Schedules API. New authenticates with the Vercel OIDC
// token in the environment, such as in a schedule command or daemon, and
// NewFromRequest with the OIDC token of an incoming request in a Vercel
// Function.
//
// A schedule command runs once per scheduled run, and the platform passes the
// run's details to it in VERCEL_SCHEDULE_* environment variables.
// MetadataFromEnv reads them into a Metadata.
package schedules
