package globalconfig

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

// ReadOptions configures a read.
type ReadOptions struct{ ConsistentRead bool }

// GetResult contains the JSON value of an item.
type GetResult struct{ Data json.RawMessage }

// GetAllResult contains the JSON values returned for a selection.
type GetAllResult struct{ Items map[string]json.RawMessage }

// HasResult indicates whether an item exists.
type HasResult struct{ Exists bool }

// DigestResult contains the server-provided digest.
type DigestResult struct{ Digest string }

// GetAll reads all items when keys is nil, or only the nonblank keys otherwise.
func (c *Client) GetAll(ctx context.Context, keys []string, options *ReadOptions) (GetAllResult, error) {
	if c == nil || c.state == nil {
		return GetAllResult{}, &ValidationError{Field: "client"}
	}
	var selected []string
	if keys != nil {
		for _, key := range keys {
			if strings.TrimSpace(key) != "" {
				selected = append(selected, key)
			}
		}
		if len(selected) == 0 {
			return GetAllResult{Items: map[string]json.RawMessage{}}, nil
		}
	}
	snapshot, available, err := c.state.developmentSnapshot(ctx, options)
	if err != nil {
		return GetAllResult{}, err
	}
	if available {
		items := make(map[string]json.RawMessage)
		if keys == nil {
			for key, value := range snapshot.items {
				items[key] = cloneValue(value)
			}
		} else {
			for _, key := range selected {
				if value, ok := snapshot.items[key]; ok {
					items[key] = cloneValue(value)
				}
			}
		}
		return GetAllResult{Items: items}, nil
	}
	response, err := c.state.fetch(ctx, http.MethodGet, "getAll", "/items", selected, options, false, validateItems)
	if err != nil {
		return GetAllResult{}, err
	}
	var items map[string]json.RawMessage
	err = json.Unmarshal(response.body, &items)
	if err != nil || items == nil {
		return GetAllResult{}, errInvalidJSON
	}
	return GetAllResult{Items: items}, nil
}

// Has checks whether an item exists without decoding its value.
func (c *Client) Has(ctx context.Context, key string, options *ReadOptions) (HasResult, error) {
	if c == nil || c.state == nil {
		return HasResult{}, &ValidationError{Field: "client"}
	}
	if strings.TrimSpace(key) == "" {
		return HasResult{}, nil
	}
	snapshot, available, err := c.state.developmentSnapshot(ctx, options)
	if err != nil {
		return HasResult{}, err
	}
	if available {
		_, exists := snapshot.items[key]
		return HasResult{Exists: exists}, nil
	}
	_, err = c.state.fetch(ctx, http.MethodHead, "has", itemPath(key), nil, options, true, nil)
	if errors.Is(err, ErrNotFound) {
		return HasResult{}, nil
	}
	if err != nil {
		return HasResult{}, err
	}
	return HasResult{Exists: true}, nil
}

// Digest reads the server-provided digest.
func (c *Client) Digest(ctx context.Context, options *ReadOptions) (DigestResult, error) {
	if c == nil || c.state == nil {
		return DigestResult{}, &ValidationError{Field: "client"}
	}
	snapshot, available, err := c.state.developmentSnapshot(ctx, options)
	if err != nil {
		return DigestResult{}, err
	}
	if available {
		return DigestResult{Digest: snapshot.digest}, nil
	}
	response, err := c.state.fetch(ctx, http.MethodGet, "digest", "/digest", nil, options, false, validateDigest)
	if err != nil {
		return DigestResult{}, err
	}
	var digest *string
	err = json.Unmarshal(response.body, &digest)
	if err != nil || digest == nil {
		return DigestResult{}, errInvalidJSON
	}
	return DigestResult{Digest: *digest}, nil
}

// Get reads one item. ErrNotFound distinguishes a missing item from JSON null.
func (c *Client) Get(ctx context.Context, key string, options *ReadOptions) (GetResult, error) {
	if c == nil || c.state == nil {
		return GetResult{}, &ValidationError{Field: "client"}
	}
	if strings.TrimSpace(key) == "" {
		return GetResult{}, ErrNotFound
	}
	snapshot, available, err := c.state.developmentSnapshot(ctx, options)
	if err != nil {
		return GetResult{}, err
	}
	if available {
		value, ok := snapshot.items[key]
		if !ok {
			return GetResult{}, ErrNotFound
		}
		return GetResult{Data: cloneValue(value)}, nil
	}
	response, err := c.state.fetch(ctx, http.MethodGet, "get", itemPath(key), nil, options, true, validateValue)
	if err != nil {
		return GetResult{}, err
	}
	return GetResult{Data: response.body}, nil
}

func validateValue(body []byte) error {
	if !json.Valid(body) {
		return errInvalidJSON
	}
	return nil
}

func validateItems(body []byte) error {
	var items map[string]json.RawMessage
	err := json.Unmarshal(body, &items)
	if err != nil || items == nil {
		return errInvalidJSON
	}
	return nil
}

func validateDigest(body []byte) error {
	var digest *string
	err := json.Unmarshal(body, &digest)
	if err != nil || digest == nil {
		return errInvalidJSON
	}
	return nil
}
