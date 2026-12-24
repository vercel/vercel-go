package queue

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

// PollOptions configures a pull subscriber.
type PollOptions struct {
	ConsumerGroup string
	// Topics defaults to the concrete topics on a ServeMux. A mux with wildcard
	// patterns or a different Handler requires explicit topics. Every topic
	// must match a registered route when the handler is a ServeMux.
	Topics []string
	// Concurrency limits the number of active message handlers (default 1).
	Concurrency int
	// VisibilityTimeout defaults to five minutes. Nonzero values must be between 30 seconds and one hour.
	VisibilityTimeout time.Duration
	// BatchSize is the maximum messages per request (default 1, maximum 10).
	BatchSize int
	// PollInterval is how long to wait after a round with no available messages (default one second).
	PollInterval   time.Duration
	CursorFallback CursorFallback
	// OnError receives handler, settlement, and transient polling errors. It
	// may be called concurrently. If nil, Poll returns the first such error.
	OnError func(error)
}

// Poll receives and handles messages until ctx is canceled. It waits for
// active handlers to exit before returning. Non-transient receive errors end Poll.
func (c *Client) Poll(ctx context.Context, handler Handler, options *PollOptions) error {
	if !c.explicitRegion {
		return invalid("ClientOptions.Region", "an explicit region is required for Poll")
	}
	opts, err := pollOptions(handler, options)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	state := pollState{opts: opts, slots: make(chan struct{}, opts.Concurrency), failures: make(chan error, 1), cancel: cancel}
	err = c.pollLoop(ctx, handler, &state)
	cancel()
	state.jobs.Wait()
	select {
	case failure := <-state.failures:
		return failure
	default:
		return err
	}
}

func pollOptions(handler Handler, options *PollOptions) (PollOptions, error) {
	if handler == nil {
		return PollOptions{}, invalid("handler", "must not be nil")
	}
	opts := PollOptions{}
	if options != nil {
		opts = *options
		opts.Topics = slices.Clone(options.Topics)
	}
	if !groupPattern.MatchString(opts.ConsumerGroup) {
		return PollOptions{}, invalid("PollOptions.ConsumerGroup", "must contain only letters, digits, underscores, or hyphens")
	}
	mux, isMux := handler.(*ServeMux)
	if isMux && mux == nil {
		return PollOptions{}, invalid("handler", "must not be nil")
	}
	if len(opts.Topics) == 0 {
		if mux != nil {
			opts.Topics = mux.Topics()
		}
		if slices.ContainsFunc(opts.Topics, func(topic string) bool { return strings.Contains(topic, "*") }) {
			return PollOptions{}, invalid("PollOptions.Topics", "explicit concrete topics are required when the mux has wildcard patterns")
		}
	}
	if len(opts.Topics) == 0 {
		return PollOptions{}, invalid("PollOptions.Topics", "at least one concrete topic is required")
	}
	seen := make(map[string]bool, len(opts.Topics))
	topics := opts.Topics[:0]
	for _, topic := range opts.Topics {
		err := validateTopic("PollOptions.Topics", topic)
		if err != nil {
			return PollOptions{}, err
		}
		if mux != nil {
			if matched, _ := mux.match(topic); matched == nil {
				return PollOptions{}, invalid("PollOptions.Topics", fmt.Sprintf("no handler registered for topic %q", topic))
			}
		}
		if !seen[topic] {
			topics = append(topics, topic)
			seen[topic] = true
		}
	}
	opts.Topics = topics
	if opts.Concurrency < 0 {
		return PollOptions{}, invalid("PollOptions.Concurrency", "must be positive")
	}
	if opts.BatchSize < 0 || opts.BatchSize > 10 {
		return PollOptions{}, invalid("PollOptions.BatchSize", "must be between 1 and 10, or zero for the default")
	}
	if opts.PollInterval < 0 {
		return PollOptions{}, invalid("PollOptions.PollInterval", "must be positive")
	}
	if opts.VisibilityTimeout == 0 {
		opts.VisibilityTimeout = defaultVisibility
	}
	if opts.VisibilityTimeout < minProcessingVisibility || opts.VisibilityTimeout > maxVisibility {
		return PollOptions{}, invalid("PollOptions.VisibilityTimeout", "must be between 30 seconds and one hour")
	}
	if !validCursor(opts.CursorFallback) {
		return PollOptions{}, invalid("PollOptions.CursorFallback", "must be earliest or latest")
	}
	opts.Concurrency = max(1, opts.Concurrency)
	opts.BatchSize = max(1, opts.BatchSize)
	if opts.PollInterval == 0 {
		opts.PollInterval = time.Second
	}
	return opts, nil
}

type pollState struct {
	opts     PollOptions
	slots    chan struct{}
	failures chan error
	cancel   context.CancelFunc
	jobs     sync.WaitGroup
}

func (p *pollState) reserve(ctx context.Context) int {
	select {
	case <-ctx.Done():
		return 0
	case p.slots <- struct{}{}:
	}
	count := 1
	for count < p.opts.BatchSize {
		select {
		case p.slots <- struct{}{}:
			count++
		default:
			return count
		}
	}
	return count
}

func (p *pollState) report(ctx context.Context, err error) {
	if ctx.Err() != nil {
		return
	}
	if p.opts.OnError != nil {
		p.opts.OnError(err)
		return
	}
	select {
	case p.failures <- err:
		p.cancel()
	default:
	}
}

func (p *pollState) handle(ctx context.Context, handler Handler, d *Delivery) {
	p.jobs.Go(func() {
		defer func() { <-p.slots }()
		err := processDelivery(ctx, d, handler, p.opts.VisibilityTimeout, true)
		if err != nil {
			var settlement *settlementError
			if !errors.As(err, &settlement) || !alreadyHandled(settlement) {
				p.report(ctx, fmt.Errorf("handle queue message %q: %w", d.ID, err))
			}
		}
	})
}

func (c *Client) pollLoop(ctx context.Context, handler Handler, p *pollState) error {
	for ctx.Err() == nil {
		anyMessages := false
		delay := p.opts.PollInterval
		for _, topic := range p.opts.Topics {
			count := p.reserve(ctx)
			if count == 0 {
				return nil
			}
			deliveries, err := c.Receive(ctx, topic, p.opts.ConsumerGroup, &ReceiveOptions{VisibilityTimeout: p.opts.VisibilityTimeout, BatchSize: count, CursorFallback: p.opts.CursorFallback})
			for range count - len(deliveries) {
				<-p.slots
			}
			if err != nil {
				if ctx.Err() != nil {
					return nil //nolint:nilerr // cancellation is a normal shutdown
				}
				err = fmt.Errorf("poll topic %q: %w", topic, err)
				if !transient(err) {
					return err
				}
				p.report(ctx, err)
				var api *APIError
				if errors.As(err, &api) {
					delay = max(delay, api.RetryAfter)
				}
				// Back off after a transient error, even if another topic was busy.
				if !wait(ctx, delay) {
					return nil
				}
				continue
			}
			if len(deliveries) > 0 {
				anyMessages = true
			}
			for _, delivery := range deliveries {
				p.handle(ctx, handler, delivery)
			}
		}
		if !anyMessages && !wait(ctx, p.opts.PollInterval) {
			return nil
		}
	}
	return nil
}
