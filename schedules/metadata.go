package schedules

import (
	"errors"
	"fmt"
	"os"
	"time"
)

// executionIDVar is set once per firing, unlike client settings such as
// VERCEL_SCHEDULE_BASE_URL that a process can inherit without being a firing.
const executionIDVar = "VERCEL_SCHEDULE_EXECUTION_ID"

// ErrNotScheduleInvocation is returned when the process was not started by a
// schedule firing, such as when a schedule command is run by hand.
var ErrNotScheduleInvocation = errors.New("schedules: not a schedule invocation: " + executionIDVar + " is not set")

// Source is how a schedule was defined.
type Source string

const (
	// SourceStatic is a schedule declared in project configuration and synced
	// on deploy.
	SourceStatic Source = "static"
	// SourceDynamic is a schedule created at runtime through the Schedules API.
	SourceDynamic Source = "dynamic"
)

// Metadata is one firing of a schedule.
type Metadata struct {
	// ScheduleID identifies the schedule.
	ScheduleID string
	// ExecutionID identifies this firing.
	ExecutionID string
	// Name is the schedule name, unique within its project and namespace.
	Name string
	// Namespace is the namespace the schedule belongs to.
	Namespace string
	// ScheduledAt is when the firing was scheduled to run, in UTC. It does not
	// include jitter, so the firing may start later.
	ScheduledAt time.Time
	// Source is how the schedule was defined.
	Source Source
	// Expression is the schedule's cron expression, or the local datetime of a
	// one-time schedule.
	Expression string
}

// MetadataFromEnv reads the current firing from the VERCEL_SCHEDULE_*
// environment variables. The platform sets them each time it runs a schedule
// command.
//
// It returns ErrNotScheduleInvocation when VERCEL_SCHEDULE_EXECUTION_ID is
// unset or empty, and a different error when another variable is missing or
// invalid.
func MetadataFromEnv() (Metadata, error) {
	return readMetadata(os.Getenv)
}

// MetadataFrom reads a firing from values without consulting the process
// environment. It reports errors the same way as MetadataFromEnv.
func MetadataFrom(values map[string]string) (Metadata, error) {
	return readMetadata(func(name string) string { return values[name] })
}

func readMetadata(getenv func(string) string) (Metadata, error) {
	executionID := getenv(executionIDVar)
	if executionID == "" {
		return Metadata{}, ErrNotScheduleInvocation
	}

	r := envReader{getenv: getenv}
	metadata := Metadata{
		ScheduleID:  r.require("VERCEL_SCHEDULE_ID"),
		ExecutionID: executionID,
		Name:        r.require("VERCEL_SCHEDULE_NAME"),
		Namespace:   r.require("VERCEL_SCHEDULE_NAMESPACE"),
		ScheduledAt: r.timestamp("VERCEL_SCHEDULE_SCHEDULED_AT"),
		Source:      Source(r.require("VERCEL_SCHEDULE_SOURCE")),
		Expression:  r.require("VERCEL_SCHEDULE_EXPRESSION"),
	}
	if r.err != nil {
		return Metadata{}, r.err
	}
	return metadata, nil
}

// envReader keeps the first error, so readMetadata can check once after
// reading every variable.
type envReader struct {
	getenv func(string) string
	err    error
}

func (r *envReader) require(name string) string {
	value := r.getenv(name)
	if value == "" && r.err == nil {
		r.err = fmt.Errorf("schedules: %s is not set", name)
	}
	return value
}

func (r *envReader) timestamp(name string) time.Time {
	raw := r.require(name)
	if r.err != nil {
		return time.Time{}
	}
	// RFC 3339 requires an offset, so a local time without one is rejected.
	value, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		r.err = fmt.Errorf("schedules: invalid %s %q: %w", name, raw, err)
		return time.Time{}
	}
	return value.UTC()
}
