package schedules_test

import (
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/vercel/vercel-go/schedules"
)

var firingEnv = map[string]string{
	"VERCEL_SCHEDULE_ID":           "schedule-id",
	"VERCEL_SCHEDULE_EXECUTION_ID": "execution-id",
	"VERCEL_SCHEDULE_NAME":         "nightly",
	"VERCEL_SCHEDULE_NAMESPACE":    "default",
	"VERCEL_SCHEDULE_SCHEDULED_AT": "2026-09-02T12:00:00.000Z",
	"VERCEL_SCHEDULE_SOURCE":       "static",
	"VERCEL_SCHEDULE_EXPRESSION":   "0 12 * * *",
}

var firing = schedules.Metadata{
	ScheduleID:  "schedule-id",
	ExecutionID: "execution-id",
	Name:        "nightly",
	Namespace:   "default",
	ScheduledAt: time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC),
	Source:      schedules.SourceStatic,
	Expression:  "0 12 * * *",
}

func withEnv(overrides map[string]string) map[string]string {
	env := maps.Clone(firingEnv)
	maps.Copy(env, overrides)
	return env
}

func TestMetadataFromEnvReadsTheProcessEnvironment(t *testing.T) {
	for name, value := range firingEnv {
		t.Setenv(name, value)
	}

	got, err := schedules.MetadataFromEnv()
	if err != nil {
		t.Fatalf("MetadataFromEnv() error = %v", err)
	}
	// ScheduledAt is normalized to UTC, so == also compares its location.
	if got != firing {
		t.Fatalf("MetadataFromEnv() = %+v; want %+v", got, firing)
	}
}

func TestMetadataFromConvertsScheduledAtToUTC(t *testing.T) {
	got, err := schedules.MetadataFrom(withEnv(map[string]string{
		"VERCEL_SCHEDULE_SCHEDULED_AT": "2026-09-02T14:00:00+02:00",
	}))
	if err != nil {
		t.Fatalf("MetadataFrom() error = %v", err)
	}
	if got != firing {
		t.Fatalf("MetadataFrom() = %+v; want %+v", got, firing)
	}
}

func TestClientSettingsAloneAreNotAFiring(t *testing.T) {
	// Schedule client settings share the prefix and outlive a firing.
	_, err := schedules.MetadataFrom(map[string]string{
		"VERCEL_SCHEDULE_BASE_URL": "https://schedules.test",
	})
	if !errors.Is(err, schedules.ErrNotScheduleInvocation) {
		t.Fatalf("MetadataFrom() error = %v; want ErrNotScheduleInvocation", err)
	}
}

func TestMetadataFromRejectsAnInvalidFiring(t *testing.T) {
	tests := []struct {
		name      string
		overrides map[string]string
		message   string
	}{
		{"empty name", map[string]string{"VERCEL_SCHEDULE_NAME": ""}, "VERCEL_SCHEDULE_NAME is not set"},
		{"missing expression", map[string]string{"VERCEL_SCHEDULE_EXPRESSION": ""}, "VERCEL_SCHEDULE_EXPRESSION is not set"},
		{"malformed time", map[string]string{"VERCEL_SCHEDULE_SCHEDULED_AT": "noon"}, `invalid VERCEL_SCHEDULE_SCHEDULED_AT "noon"`},
		{"time without offset", map[string]string{"VERCEL_SCHEDULE_SCHEDULED_AT": "2026-09-02T12:00:00"}, "invalid VERCEL_SCHEDULE_SCHEDULED_AT"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := schedules.MetadataFrom(withEnv(tt.overrides))
			if err == nil || !strings.Contains(err.Error(), tt.message) {
				t.Fatalf("MetadataFrom() error = %v; want it to contain %q", err, tt.message)
			}
			if errors.Is(err, schedules.ErrNotScheduleInvocation) {
				t.Fatalf("MetadataFrom() error = %v; want a parse error, not ErrNotScheduleInvocation", err)
			}
			if got != (schedules.Metadata{}) {
				t.Fatalf("MetadataFrom() = %+v; want the zero Metadata on error", got)
			}
		})
	}
}
