package schedules

import (
	"fmt"
	"time"
)

// State is whether a schedule fires.
type State string

const (
	// StateActive is a schedule that fires.
	StateActive State = "active"
	// StateInactive is a disabled schedule.
	StateInactive State = "inactive"
)

// TargetType is the kind of destination a schedule dispatches to.
type TargetType string

const (
	// TargetQueue sends each firing to a Vercel Queue topic.
	TargetQueue TargetType = "queue"
	// TargetFunction invokes a function build output.
	TargetFunction TargetType = "function"
	// TargetPath requests a path of the deployment.
	TargetPath TargetType = "path"
)

// Expression is when a schedule fires. Set exactly one field.
type Expression struct {
	// Cron is a five-field crontab expression, such as "0 3 * * *", for a
	// recurring schedule. It is evaluated in the schedule's timezone.
	Cron string
	// At is when a one-off schedule fires.
	//
	// The service has minute precision, so a time with seconds is rounded up
	// to the next minute, which never fires before At. A schedule read back
	// holds the instant its stored wall-clock time names in its timezone.
	At time.Time
}

// Target is where each firing of a schedule is dispatched. Type selects the
// fields that apply.
type Target struct {
	Type TargetType
	// Topic is the Vercel Queue topic of a queue target.
	Topic string
	// Function is the output path of a function target.
	Function string
	// Service is the service a function target belongs to, when Function is a
	// path within it.
	Service string
	// Path is the deployment path of a path target, starting with "/".
	Path string
	// RequestMethod is the HTTP method a path target is requested with. The
	// service uses POST when it is empty.
	RequestMethod string
}

// Schedule is a schedule as the Schedules API stores it. A schedule is
// addressed by its Name within its Namespace.
type Schedule struct {
	// ScheduleID is the identifier the service assigned.
	ScheduleID string
	// OwnerID is the team that owns the schedule.
	OwnerID string
	// ProjectID is the project the schedule belongs to.
	ProjectID string
	// Name is unique within the project and namespace.
	Name string
	// Namespace is the namespace the schedule belongs to.
	Namespace string
	// Expression is when the schedule fires.
	Expression Expression
	// Timezone is the IANA timezone the expression is evaluated in.
	Timezone string
	// Jitter is the window after the scheduled time that delivery is spread
	// over, or zero.
	Jitter time.Duration
	// Target is where each firing is dispatched.
	Target Target
	// State is whether the schedule fires.
	State State
	// ActiveUntil is when the schedule is disabled again, if it was enabled
	// with EnableOptions.Until. It is zero unless the schedule is active and
	// that time is in the future.
	ActiveUntil time.Time
	// Source is how the schedule was defined.
	Source Source
	// CreatedAt is when the schedule was created.
	CreatedAt time.Time
	// UpdatedAt is when the schedule last changed.
	UpdatedAt time.Time
}

// ListResult is one page of schedules.
type ListResult struct {
	Schedules []Schedule
	// Cursor requests the next page through ListOptions.Cursor. It is empty on
	// the last page.
	Cursor string
}

// wallClockLayout is how the service stores a one-off schedule's time: a
// wall-clock time with no offset, read in the schedule's timezone.
const wallClockLayout = "2006-01-02T15:04:05"

type wireExpression struct {
	Type string `json:"type"`
	Cron string `json:"cron,omitempty"`
	At   string `json:"at,omitempty"`
}

type wireTarget struct {
	Type          string `json:"type"`
	Topic         string `json:"topic,omitempty"`
	Function      string `json:"function,omitempty"`
	Service       string `json:"service,omitempty"`
	Path          string `json:"path,omitempty"`
	RequestMethod string `json:"requestMethod,omitempty"`
}

type wireSchedule struct {
	ScheduleID  string         `json:"scheduleId"`
	OwnerID     string         `json:"ownerId"`
	ProjectID   string         `json:"projectId"`
	Name        string         `json:"name"`
	Namespace   string         `json:"namespace"`
	Expression  wireExpression `json:"expression"`
	Timezone    string         `json:"timezone"`
	Jitter      int64          `json:"jitter"`
	Target      wireTarget     `json:"target"`
	State       string         `json:"state"`
	ActiveUntil int64          `json:"activeUntil"`
	Source      string         `json:"source"`
	CreatedAt   int64          `json:"createdAt"`
	UpdatedAt   int64          `json:"updatedAt"`
}

type wireListResult struct {
	Data   []wireSchedule `json:"data"`
	Cursor string         `json:"cursor"`
}

func (w wireSchedule) schedule() (Schedule, error) {
	expression, err := w.Expression.expression(w.Timezone)
	if err != nil {
		return Schedule{}, err
	}

	return Schedule{
		ScheduleID: w.ScheduleID,
		OwnerID:    w.OwnerID,
		ProjectID:  w.ProjectID,
		Name:       w.Name,
		Namespace:  w.Namespace,
		Expression: expression,
		Timezone:   w.Timezone,
		Jitter:     time.Duration(w.Jitter) * time.Minute,
		Target: Target{
			Type:          TargetType(w.Target.Type),
			Topic:         w.Target.Topic,
			Function:      w.Target.Function,
			Service:       w.Target.Service,
			Path:          w.Target.Path,
			RequestMethod: w.Target.RequestMethod,
		},
		State:       State(w.State),
		ActiveUntil: fromUnixMilli(w.ActiveUntil),
		Source:      Source(w.Source),
		CreatedAt:   fromUnixMilli(w.CreatedAt),
		UpdatedAt:   fromUnixMilli(w.UpdatedAt),
	}, nil
}

func (w wireExpression) expression(timezone string) (Expression, error) {
	switch w.Type {
	case "cron":
		return Expression{Cron: w.Cron}, nil
	case "single":
		location, err := time.LoadLocation(timezone)
		if err != nil {
			return Expression{}, fmt.Errorf("schedules: load timezone %q of a one-off schedule (import time/tzdata in a binary without the system time zone database): %w", timezone, err)
		}
		// The service accepts the time with or without its seconds
		at, err := time.ParseInLocation(wallClockLayout, w.At, location)
		if err != nil {
			at, err = time.ParseInLocation("2006-01-02T15:04", w.At, location)
		}
		if err != nil {
			return Expression{}, fmt.Errorf("schedules: parse one-off time %q: %w", w.At, err)
		}

		return Expression{At: at}, nil
	default:
		return Expression{}, fmt.Errorf("schedules: unknown expression type %q", w.Type)
	}
}

func fromUnixMilli(milliseconds int64) time.Time {
	if milliseconds == 0 {
		return time.Time{}
	}

	return time.UnixMilli(milliseconds).UTC()
}
