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
	interval := min(60*time.Second, max(10*time.Second, visibility/5))
	first := interval
	if deadline := d.VisibilityDeadline; !deadline.IsZero() {
		first = min(first, max(0, time.Until(deadline)-interval))
	}
	go loop.run(ctx, first, interval, func(ctx context.Context) error { return d.ChangeVisibility(ctx, visibility) })
	return loop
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
			next = min(next, time.Second)
		}
		timer.Reset(next)
	}
}

// stopForChange lets an outstanding renewal finish before sending a new timeout.
// If the renewal is stuck, cancel it and still attempt the requested delay.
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

func processDelivery(ctx context.Context, d *Delivery, handler Handler, visibility time.Duration) error {
	renewal := startRenewal(ctx, d, visibility)
	defer renewal.cancel()
	err := handler.HandleMessage(ctx, &d.Message)
	if err == nil {
		// DELETE cannot be undone by an in-flight renewal. Cancel without waiting.
		renewal.cancel()
		return settleDelivery(ctx, d.Ack)
	}
	var retry *retryAfterError
	if !errors.As(err, &retry) {
		return fmt.Errorf("queue handler: %w", err)
	}
	err = validateVisibility("RetryAfter.delay", retry.delay)
	if err != nil {
		return err
	}
	err = renewal.stopForChange(ctx)
	if err != nil {
		return err
	}
	return settleDelivery(ctx, func(ctx context.Context) error { return d.ChangeVisibility(ctx, retry.delay) })
}

func retrySettlement(ctx context.Context, action func(context.Context) error) error {
	for attempt := range 3 {
		err := action(ctx)
		if err == nil || attempt == 2 || !transient(err) {
			return err
		}
		if !wait(ctx, time.Duration(attempt+1)*100*time.Millisecond) {
			return fmt.Errorf("settle queue lease: %w", ctx.Err())
		}
	}
	return nil
}

func transient(err error) bool {
	if errors.Is(err, context.Canceled) {
		return false
	}
	var api *APIError
	if errors.As(err, &api) {
		return api.StatusCode >= 500
	}
	var network net.Error
	return errors.As(err, &network) || errors.Is(err, io.ErrUnexpectedEOF)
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
