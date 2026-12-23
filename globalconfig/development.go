package globalconfig

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
)

type developmentSnapshot struct {
	items  map[string]json.RawMessage
	digest string
}

type developmentFlight struct {
	done     chan struct{}
	snapshot *developmentSnapshot
	err      error
}

type developmentState struct {
	mu       sync.Mutex
	snapshot *developmentSnapshot
	flight   *developmentFlight
}

func (s *clientState) developmentSnapshot(ctx context.Context, options *ReadOptions) (developmentSnapshot, bool, error) {
	if ctx == nil {
		return developmentSnapshot{}, false, &ValidationError{Field: "context"}
	}
	if !s.development || options != nil && options.ConsistentRead {
		return developmentSnapshot{}, false, nil
	}
	err := ctx.Err()
	if err != nil {
		return developmentSnapshot{}, false, fmt.Errorf("globalconfig: development read: %w", err)
	}
	d := &s.developmentState
	d.mu.Lock()
	if d.flight == nil {
		d.flight = &developmentFlight{done: make(chan struct{})}
		go s.loadDevelopment(context.WithoutCancel(ctx), d.flight)
	}
	flight := d.flight
	if d.snapshot != nil {
		snapshot := *d.snapshot
		d.mu.Unlock()
		return snapshot, true, nil
	}
	d.mu.Unlock()
	select {
	case <-ctx.Done():
		return developmentSnapshot{}, false, fmt.Errorf("globalconfig: development read: %w", ctx.Err())
	case <-flight.done:
		if flight.snapshot == nil {
			return developmentSnapshot{}, false, flight.err
		}
		return *flight.snapshot, true, flight.err
	}
}

func (s *clientState) loadDevelopment(parent context.Context, flight *developmentFlight) {
	ctx, cancel := context.WithTimeout(parent, s.httpClient.Timeout)
	defer cancel()
	response, err := s.fetch(ctx, http.MethodGet, "getAll", "/items", nil, nil, false, validateItems)
	var snapshot *developmentSnapshot
	if err == nil {
		var items map[string]json.RawMessage
		if json.Unmarshal(response.body, &items) != nil || items == nil {
			err = errInvalidJSON
		} else {
			snapshot = &developmentSnapshot{items: items, digest: response.digest}
		}
	} else {
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			err = nil
		}
	}
	d := &s.developmentState
	d.mu.Lock()
	d.snapshot = snapshot
	flight.snapshot = snapshot
	flight.err = err
	d.flight = nil
	close(flight.done)
	d.mu.Unlock()
}

func cloneValue(value json.RawMessage) json.RawMessage {
	return append(json.RawMessage(nil), value...)
}
