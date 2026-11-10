package schedules_test

import (
	"maps"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/vercel/vercel-go/schedules"
)

var runEnv = map[string]string{
	"VERCEL_SCHEDULE_ID":           "schedule-id",
	"VERCEL_SCHEDULE_EXECUTION_ID": "execution-id",
	"VERCEL_SCHEDULE_NAME":         "nightly",
	"VERCEL_SCHEDULE_NAMESPACE":    "default",
	"VERCEL_SCHEDULE_SCHEDULED_AT": "2026-09-02T12:00:00.000Z",
	"VERCEL_SCHEDULE_SOURCE":       "static",
	"VERCEL_SCHEDULE_EXPRESSION":   "0 12 * * *",
}

var run = schedules.Metadata{
	ScheduleID:  "schedule-id",
	ExecutionID: "execution-id",
	Name:        "nightly",
	Namespace:   "default",
	ScheduledAt: time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC),
	Source:      schedules.SourceStatic,
	Expression:  "0 12 * * *",
}

func withEnv(overrides map[string]string) map[string]string {
	env := maps.Clone(runEnv)
	maps.Copy(env, overrides)
	return env
}

func TestMetadataFromEnvReadsTheProcessEnvironment(t *testing.T) {
	for name, value := range runEnv {
		t.Setenv(name, value)
	}

	got, err := schedules.MetadataFromEnv()
	require.NoError(t, err)
	require.Equal(t, run, got)
}

func TestClientSettingsAloneAreNotARun(t *testing.T) {
	// Schedule client settings share the prefix and outlive a run.
	_, err := schedules.MetadataFrom(map[string]string{
		"VERCEL_SCHEDULE_BASE_URL": "https://schedules.test",
	})
	require.ErrorIs(t, err, schedules.ErrNotScheduledRun)
}

func TestMetadataFromRejectsAnInvalidRun(t *testing.T) {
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
			require.ErrorContains(t, err, tt.message)
			require.NotErrorIs(t, err, schedules.ErrNotScheduledRun)
			require.Zero(t, got)
		})
	}
}
