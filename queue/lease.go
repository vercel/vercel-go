package queue

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"time"
)

const (
	defaultVisibility       = 5 * time.Minute
	minProcessingVisibility = 30 * time.Second
	renewalSettleTimeout    = 5 * time.Second
	pollSettlementTimeout   = 30 * time.Second
)

type retryAfterError struct {
	delay time.Duration
	cause error
}

func (e *retryAfterError) Error() string {
	if e.cause == nil {
		return fmt.Sprintf("retry queue message after %s", e.delay)
	}
	return fmt.Sprintf("retry queue message after %s: %v", e.delay, e.cause)
}

func (e *retryAfterError) Unwrap() error { return e.cause }

// RetryAfter directs the consumer to make the message visible again after delay.
// The delay must be between zero and one hour. Err may be nil.
func RetryAfter(delay time.Duration, err error) error {
	return &retryAfterError{delay: delay, cause: err}
}

type renewal struct {
	cancel context.CancelFunc
	stop   chan struct{}
	done   chan struct{}
}

func startRenewal(ctx context.Context, d *Delivery, visibility time.Duration) *renewal {
	ctx, cancel := context.WithCancel(ctx)
	loop := &renewal{cancel: cancel, stop: make(chan struct{}), done: make(chan struct{})}
	interval := renewalInterval(visibility)
	first := firstRenewalDelay(interval, d.VisibilityDeadline, time.Now())
	go loop.run(ctx, first, interval, func(ctx context.Context) error { return d.ChangeVisibility(ctx, visibility) })
	return loop
}

func renewalInterval(visibility time.Duration) time.Duration {
	return min(time.Minute, max(10*time.Second, visibility/5))
}

func firstRenewalDelay(interval time.Duration, deadline, now time.Time) time.Duration {
	if deadline.IsZero() {
		return interval
	}
	remaining := deadline.Sub(now)
	if remaining <= 0 {
		return 0
	}
	return renewalInterval(remaining)
}

func (r *renewal) run(ctx context.Context, first, interval time.Duration, extend func(context.Context) error) {
	defer close(r.done)
	timer := time.NewTimer(first)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.stop:
			return
		case <-timer.C:
		}
		select {
		case <-ctx.Done():
			return
		case <-r.stop:
			return
		default:
		}
		err := extend(ctx)
		if err != nil && !transient(err) {
			return
		}
		next := interval
		if err != nil {
			next = apiRetryDelay(err, time.Second)
		}
		timer.Reset(next)
	}
}

// stopForChange lets an outstanding renewal finish before settling the lease.
// If the renewal is stuck, cancel it and still attempt settlement.
func (r *renewal) stopForChange(ctx context.Context) error {
	close(r.stop)
	timer := time.NewTimer(renewalSettleTimeout)
	defer timer.Stop()
	select {
	case <-r.done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("settle queue lease: %w", ctx.Err())
	case <-timer.C:
		r.cancel()
		return nil
	}
}

type settlementError struct{ cause error }

func (e *settlementError) Error() string { return "settle queue delivery: " + e.cause.Error() }
func (e *settlementError) Unwrap() error { return e.cause }

func settleDelivery(ctx context.Context, action func(context.Context) error) error {
	err := retrySettlement(ctx, action)
	if err != nil {
		return &settlementError{cause: err}
	}
	return nil
}

func processDelivery(ctx context.Context, d *Delivery, handler Handler, visibility time.Duration, drain bool) error {
	leaseCtx := ctx
	if drain {
		// Poll cancels the handler on shutdown, but the lease stays active while
		// the handler exits and until settlement takes over.
		leaseCtx = context.WithoutCancel(ctx)
	}
	renewal := startRenewal(leaseCtx, d, visibility)
	defer renewal.cancel()
	err := handler.HandleMessage(ctx, &d.Message)
	action := d.Ack
	if err != nil {
		var retry *retryAfterError
		if !errors.As(err, &retry) {
			return fmt.Errorf("queue handler: %w", err)
		}
		validationErr := validateVisibility("RetryAfter.delay", retry.delay)
		if validationErr != nil {
			return validationErr
		}
		action = func(ctx context.Context) error { return d.ChangeVisibility(ctx, retry.delay) }
	}
	if drain {
		var cancel context.CancelFunc
		leaseCtx, cancel = context.WithTimeout(leaseCtx, pollSettlementTimeout)
		defer cancel()
	}
	err = renewal.stopForChange(leaseCtx)
	if err != nil {
		return err
	}
	return settleDelivery(leaseCtx, action)
}

func retrySettlement(ctx context.Context, action func(context.Context) error) error {
	for attempt := range 3 {
		err := action(ctx)
		if err == nil || attempt == 2 || !transient(err) {
			return err
		}
		if !wait(ctx, apiRetryDelay(err, time.Duration(attempt+1)*100*time.Millisecond)) {
			return fmt.Errorf("settle queue lease: %w", ctx.Err())
		}
	}
	return nil
}

func transient(err error) bool {
	if errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, ErrRateLimited) {
		return true
	}
	var api *APIError
	if errors.As(err, &api) {
		return api.StatusCode >= 500
	}
	var network net.Error
	return errors.As(err, &network) || errors.Is(err, io.ErrUnexpectedEOF)
}

func apiRetryDelay(err error, fallback time.Duration) time.Duration {
	var api *APIError
	if errors.As(err, &api) && api.RetryAfter > 0 {
		return api.RetryAfter
	}
	return fallback
}

func wait(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
