package schedules

import "time"

// CreateOptions configures Create.
type CreateOptions struct {
	// Namespace groups the schedule. The service uses "default" when it is
	// empty.
	Namespace string
	// Timezone is the IANA timezone, such as "America/Los_Angeles", the
	// expression is evaluated in.
	//
	// An Expression.At is rendered in it. Without one, an Expression.At is
	// sent in UTC, which keeps the instant, and a cron expression is evaluated
	// in UTC.
	Timezone string
	// Jitter spreads delivery over this window after the scheduled time. It
	// must be a whole number of minutes, and zero sends none.
	Jitter time.Duration
	// Payload is a JSON-serializable value delivered with each firing. Nil
	// sends none.
	Payload any
}

// UpdateOptions configures Update. Zero fields leave the schedule's value
// unchanged.
type UpdateOptions struct {
	// Namespace is the namespace the schedule belongs to. The service uses
	// "default" when it is empty.
	Namespace string
	// Expression replaces when the schedule fires. The service rejects a
	// change between a cron and a one-off schedule.
	Expression Expression
	// Timezone replaces the IANA timezone. A new Expression.At is rendered in
	// it, and without one, a new Expression.At is sent in UTC and sets the
	// timezone to UTC.
	Timezone string
	// Topic replaces the Vercel Queue topic each firing is sent to.
	Topic string
	// Jitter replaces the delivery window, in whole minutes.
	Jitter time.Duration
	// RemoveJitter removes the jitter. It cannot be combined with Jitter.
	RemoveJitter bool
	// Payload replaces the JSON-serializable value delivered with each
	// firing.
	Payload any
	// RemovePayload removes the payload. It cannot be combined with Payload.
	RemovePayload bool
}

// GetOptions configures Get.
type GetOptions struct {
	// Namespace is the namespace the schedule belongs to. The service uses
	// "default" when it is empty.
	Namespace string
}

// ListOptions configures List.
type ListOptions struct {
	// Namespace restricts the listing to one namespace. The service uses
	// "default" when it is empty.
	Namespace string
	// Cursor is ListResult.Cursor of the previous page.
	Cursor string
	// Limit caps how many schedules the page holds, and zero leaves the page
	// size to the service.
	Limit int
}

// ListAllOptions configures ListAll. It has no Cursor field, because ListAll
// follows the cursor itself.
type ListAllOptions struct {
	// Namespace restricts the listing to one namespace. The service uses
	// "default" when it is empty.
	Namespace string
	// Limit caps how many schedules each page holds, and zero leaves the page
	// size to the service.
	Limit int
}

// DeleteOptions configures Delete.
type DeleteOptions struct {
	// Namespace is the namespace the schedule belongs to. The service uses
	// "default" when it is empty.
	Namespace string
}

// EnableOptions configures Enable.
type EnableOptions struct {
	// Namespace is the namespace the schedule belongs to. The service uses
	// "default" when it is empty.
	Namespace string
	// Until enables the schedule only until this time, after which it is
	// disabled again. It must be in the future, and replaces the time on a
	// schedule already enabled until one.
	//
	// Zero enables the schedule indefinitely, which also clears any existing
	// time.
	Until time.Time
}

// DisableOptions configures Disable.
type DisableOptions struct {
	// Namespace is the namespace the schedule belongs to. The service uses
	// "default" when it is empty.
	Namespace string
}

// InvokeOptions configures Invoke.
type InvokeOptions struct {
	// Namespace is the namespace the schedule belongs to. The service uses
	// "default" when it is empty.
	Namespace string
}
