package schedules

import (
	"context"
	"iter"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// Create creates a schedule that sends each firing to the Vercel Queue topic.
//
// Name is unique within the project and namespace, and a taken one fails with
// ErrAlreadyExists.
func (c *Client) Create(ctx context.Context, name string, expression Expression, topic string, options *CreateOptions) (Schedule, error) {
	err := validateName(name)
	if err != nil {
		return Schedule{}, err
	}
	value := optionsValue(options)

	if !expression.isSet() {
		return Schedule{}, newValidationError("expression", "schedules: expression needs Cron or At")
	}
	wireExpr, timezone, err := renderExpression(expression, value.Timezone, "CreateOptions")
	if err != nil {
		return Schedule{}, err
	}
	jitter, err := jitterMinutes(value.Jitter, "CreateOptions.Jitter")
	if err != nil {
		return Schedule{}, err
	}

	body := struct {
		Name       string         `json:"name"`
		Namespace  string         `json:"namespace,omitempty"`
		Expression wireExpression `json:"expression"`
		Timezone   string         `json:"timezone,omitempty"`
		Jitter     int64          `json:"jitter,omitempty"`
		Target     wireTarget     `json:"target"`
		Payload    any            `json:"payload,omitempty"`
	}{
		Name:       name,
		Namespace:  value.Namespace,
		Expression: wireExpr,
		Timezone:   timezone,
		Jitter:     jitter,
		Target:     wireTarget{Type: string(TargetQueue), Topic: topic},
		Payload:    value.Payload,
	}

	return c.schedule(ctx, http.MethodPost, "/v1/schedules", nil, body)
}

// List returns one page of schedules.
func (c *Client) List(ctx context.Context, options *ListOptions) (ListResult, error) {
	value := optionsValue(options)

	return c.list(ctx, value.Namespace, value.Cursor, value.Limit, "ListOptions.Limit")
}

// ListAll iterates every schedule, requesting the next page as the caller
// consumes the current one.
func (c *Client) ListAll(ctx context.Context, options *ListAllOptions) iter.Seq2[Schedule, error] {
	return func(yield func(Schedule, error) bool) {
		value := optionsValue(options)
		cursor := ""

		for {
			page, err := c.list(ctx, value.Namespace, cursor, value.Limit, "ListAllOptions.Limit")
			if err != nil {
				yield(Schedule{}, err)
				return
			}

			for _, schedule := range page.Schedules {
				if !yield(schedule, nil) {
					return
				}
			}

			if page.Cursor == "" {
				return
			}
			cursor = page.Cursor
		}
	}
}

func (c *Client) list(ctx context.Context, namespace string, cursor string, limit int, limitParameter string) (ListResult, error) {
	if limit < 0 {
		return ListResult{}, newValidationError(limitParameter, "schedules: "+limitParameter+" cannot be negative")
	}

	query := make(url.Values)
	if namespace != "" {
		query.Set("namespace", namespace)
	}
	if cursor != "" {
		query.Set("cursor", cursor)
	}
	if limit > 0 {
		query.Set("limit", strconv.Itoa(limit))
	}

	var page wireListResult
	err := c.do(ctx, http.MethodGet, "/v1/schedules", query, nil, &page)
	if err != nil {
		return ListResult{}, err
	}

	result := ListResult{Schedules: make([]Schedule, 0, len(page.Data)), Cursor: page.Cursor}
	for _, item := range page.Data {
		schedule, err := item.schedule()
		if err != nil {
			return ListResult{}, err
		}
		result.Schedules = append(result.Schedules, schedule)
	}

	return result, nil
}

// Get returns one schedule. A missing schedule fails with ErrNotFound.
func (c *Client) Get(ctx context.Context, name string, options *GetOptions) (Schedule, error) {
	err := validateName(name)
	if err != nil {
		return Schedule{}, err
	}
	value := optionsValue(options)

	return c.schedule(ctx, http.MethodGet, schedulePath(name, ""), namespaceQuery(value.Namespace), nil)
}

// Update changes the fields options sets and returns the updated schedule.
//
// Static schedules, declared in project configuration, cannot be updated and
// fail with the code "static_schedule". Enable or disable them instead.
func (c *Client) Update(ctx context.Context, name string, options *UpdateOptions) (Schedule, error) {
	err := validateName(name)
	if err != nil {
		return Schedule{}, err
	}
	value := optionsValue(options)

	// jitter and payload send JSON null to remove the value, so the body is a map
	body := make(map[string]any)
	if value.Expression.isSet() {
		wireExpr, timezone, err := renderExpression(value.Expression, value.Timezone, "UpdateOptions")
		if err != nil {
			return Schedule{}, err
		}
		body["expression"] = wireExpr
		if timezone != "" {
			body["timezone"] = timezone
		}
	} else if value.Timezone != "" {
		body["timezone"] = value.Timezone
	}

	if value.Topic != "" {
		body["target"] = wireTarget{Type: string(TargetQueue), Topic: value.Topic}
	}

	switch {
	case value.RemoveJitter && value.Jitter != 0:
		return Schedule{}, newValidationError("UpdateOptions.RemoveJitter", "schedules: set UpdateOptions.Jitter or UpdateOptions.RemoveJitter, not both")
	case value.RemoveJitter:
		body["jitter"] = nil
	case value.Jitter != 0:
		jitter, err := jitterMinutes(value.Jitter, "UpdateOptions.Jitter")
		if err != nil {
			return Schedule{}, err
		}
		body["jitter"] = jitter
	}

	switch {
	case value.RemovePayload && value.Payload != nil:
		return Schedule{}, newValidationError("UpdateOptions.RemovePayload", "schedules: set UpdateOptions.Payload or UpdateOptions.RemovePayload, not both")
	case value.RemovePayload:
		body["payload"] = nil
	case value.Payload != nil:
		body["payload"] = value.Payload
	}

	return c.schedule(ctx, http.MethodPatch, schedulePath(name, ""), namespaceQuery(value.Namespace), body)
}

// Delete deletes a schedule and drops its pending firings.
//
// Static schedules cannot be deleted and fail with the code "static_schedule".
func (c *Client) Delete(ctx context.Context, name string, options *DeleteOptions) error {
	err := validateName(name)
	if err != nil {
		return err
	}
	value := optionsValue(options)

	return c.do(ctx, http.MethodDelete, schedulePath(name, ""), namespaceQuery(value.Namespace), nil, nil)
}

// Enable resumes a disabled schedule and returns it.
func (c *Client) Enable(ctx context.Context, name string, options *EnableOptions) (Schedule, error) {
	err := validateName(name)
	if err != nil {
		return Schedule{}, err
	}
	value := optionsValue(options)

	var body any
	if !value.Until.IsZero() {
		body = struct {
			Until int64 `json:"until"`
		}{Until: value.Until.UnixMilli()}
	}

	return c.schedule(ctx, http.MethodPost, schedulePath(name, "/enable"), namespaceQuery(value.Namespace), body)
}

// Disable pauses a schedule without deleting it and returns it.
func (c *Client) Disable(ctx context.Context, name string, options *DisableOptions) (Schedule, error) {
	err := validateName(name)
	if err != nil {
		return Schedule{}, err
	}
	value := optionsValue(options)

	return c.schedule(ctx, http.MethodPost, schedulePath(name, "/disable"), namespaceQuery(value.Namespace), nil)
}

// Invoke fires a schedule now, outside its cadence. It returns once the
// service accepts the firing, and the dispatch runs asynchronously.
func (c *Client) Invoke(ctx context.Context, name string, options *InvokeOptions) error {
	err := validateName(name)
	if err != nil {
		return err
	}
	value := optionsValue(options)

	return c.do(ctx, http.MethodPost, schedulePath(name, "/invoke"), namespaceQuery(value.Namespace), nil, nil)
}

func (c *Client) schedule(ctx context.Context, method string, path string, query url.Values, body any) (Schedule, error) {
	var wire wireSchedule
	err := c.do(ctx, method, path, query, body, &wire)
	if err != nil {
		return Schedule{}, err
	}

	return wire.schedule()
}

func (e Expression) isSet() bool {
	return e.Cron != "" || !e.At.IsZero()
}

// renderExpression returns the wire expression and the timezone to send with
// it, which is empty for a cron expression without one.
func renderExpression(expression Expression, timezone string, options string) (wireExpression, string, error) {
	if expression.Cron != "" && !expression.At.IsZero() {
		return wireExpression{}, "", newValidationError("expression", "schedules: set Expression.Cron or Expression.At, not both")
	}
	if expression.Cron != "" {
		return wireExpression{Type: "cron", Cron: expression.Cron}, timezone, nil
	}

	// A time.Time does not reliably name an IANA zone, and time.Now() is in
	// time.Local, so without a timezone the instant is sent in UTC
	location := time.UTC
	if timezone == "" {
		timezone = "UTC"
	} else {
		loaded, err := time.LoadLocation(timezone)
		if err != nil {
			return wireExpression{}, "", newValidationError(options+".Timezone", "schedules: "+options+".Timezone "+strconv.Quote(timezone)+" is not a known IANA timezone (import time/tzdata in a binary without the system time zone database)")
		}
		location = loaded
	}

	// Rounding up never fires before At, and never moves a future At into the past
	at := expression.At.In(location)
	if at.Second() != 0 || at.Nanosecond() != 0 {
		at = at.Truncate(time.Minute).Add(time.Minute)
	}

	return wireExpression{Type: "single", At: at.Format(wallClockLayout)}, timezone, nil
}

func jitterMinutes(jitter time.Duration, parameter string) (int64, error) {
	if jitter < 0 || jitter%time.Minute != 0 {
		return 0, newValidationError(parameter, "schedules: "+parameter+" must be a positive whole number of minutes, got "+jitter.String())
	}

	return int64(jitter / time.Minute), nil
}

func validateName(name string) error {
	// URL parsing drops an empty segment and resolves "." and "..", so these
	// would reach the list route or another schedule
	if name == "" || name == "." || name == ".." {
		return newValidationError("name", "schedules: invalid schedule name "+strconv.Quote(name)+": names can't be empty, \".\" or \"..\"")
	}

	return nil
}

func schedulePath(name string, suffix string) string {
	return "/v1/schedules/" + url.PathEscape(name) + suffix
}

func namespaceQuery(namespace string) url.Values {
	if namespace == "" {
		return nil
	}

	return url.Values{"namespace": []string{namespace}}
}
