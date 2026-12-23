package queue

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// Message is a buffered message and the metadata associated with its delivery.
type Message struct {
	ID                 string
	Topic              string
	ConsumerGroup      string
	Region             string
	DeliveryCount      int
	CreatedAt          time.Time
	ExpiresAt          time.Time
	VisibilityDeadline time.Time
	ContentType        string
	Body               []byte
}

// Unmarshal decodes the message body as JSON into v.
func (m *Message) Unmarshal(v any) error {
	err := json.Unmarshal(m.Body, v)
	if err != nil {
		return fmt.Errorf("decode queue message: %w", err)
	}
	return nil
}

// Handler processes one message. Return nil to acknowledge it, RetryAfter to
// reschedule it, or another error to leave it unacknowledged.
type Handler interface {
	HandleMessage(ctx context.Context, msg *Message) error
}

// HandlerFunc adapts a function to a Handler.
type HandlerFunc func(ctx context.Context, msg *Message) error

// HandleMessage implements Handler.
func (f HandlerFunc) HandleMessage(ctx context.Context, msg *Message) error { return f(ctx, msg) }

// Middleware wraps a Handler.
type Middleware func(Handler) Handler

// ServeMux routes a message to its exact topic or longest matching wildcard
// prefix. The zero value is ready to use.
type ServeMux struct {
	mu         sync.RWMutex
	routes     map[string]Handler
	middleware []Middleware
}

// NewServeMux creates a topic router.
func NewServeMux() *ServeMux { return &ServeMux{} }

// Use adds middleware to all routes in registration order (first is outermost).
func (m *ServeMux) Use(mw ...Middleware) {
	for _, item := range mw {
		if item == nil {
			panic("queue: nil middleware")
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.middleware = append(m.middleware, mw...)
}

// Handle registers a handler for a topic or a trailing wildcard such as orders.*.
// It panics on an invalid or duplicate pattern or a nil handler.
func (m *ServeMux) Handle(pattern string, h Handler) {
	prefix, wild := strings.CutSuffix(pattern, "*")
	if h == nil || (pattern != "*" && (!topicPattern.MatchString(prefix) || (!wild && strings.HasSuffix(pattern, ".")))) {
		panic("queue: invalid topic pattern or nil handler")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.routes[pattern] != nil {
		panic("queue: duplicate topic pattern " + pattern)
	}
	if m.routes == nil {
		m.routes = make(map[string]Handler)
	}
	m.routes[pattern] = h
}

// HandleFunc registers a function for a topic pattern.
func (m *ServeMux) HandleFunc(pattern string, f func(context.Context, *Message) error) {
	if f == nil {
		panic("queue: nil handler")
	}
	m.Handle(pattern, HandlerFunc(f))
}

// Topics returns a sorted snapshot of the registered patterns, including wildcards.
func (m *ServeMux) Topics() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	topics := make([]string, 0, len(m.routes))
	for pattern := range m.routes {
		topics = append(topics, pattern)
	}
	slices.Sort(topics)
	return topics
}

// HandleMessage dispatches a message to the most specific registered pattern.
func (m *ServeMux) HandleMessage(ctx context.Context, msg *Message) error {
	h, middleware := m.match(msg.Topic)
	if h == nil {
		return fmt.Errorf("queue: no handler for topic %q", msg.Topic)
	}
	for _, wrap := range slices.Backward(middleware) {
		h = wrap(h)
	}
	err := h.HandleMessage(ctx, msg)
	if err != nil {
		return fmt.Errorf("handle topic %q: %w", msg.Topic, err)
	}
	return nil
}

func (m *ServeMux) match(topic string) (Handler, []Middleware) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	handler := m.routes[topic]
	if handler == nil {
		longest := -1
		for pattern, h := range m.routes {
			prefix, wild := strings.CutSuffix(pattern, "*")
			if wild && len(prefix) > longest && strings.HasPrefix(topic, prefix) {
				handler, longest = h, len(prefix)
			}
		}
	}
	return handler, slices.Clone(m.middleware)
}

// Topics in the Go subscriber spec can contain dots, like orders.created.
var topicPattern = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9_.-]*$`)
var groupPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func validateTopic(field, topic string) error {
	if !topicPattern.MatchString(topic) || strings.HasSuffix(topic, ".") {
		return invalid(field, "must be a concrete topic name containing letters, digits, dots, underscores, or hyphens")
	}
	return nil
}
