package cache

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"
)

// GetOptions configures Get. It currently has no fields.
type GetOptions struct{}

// GetResult contains a fresh JSON value. Data may be JSON null, which is a hit.
type GetResult struct{ Data json.RawMessage }

// Get returns ErrNotFound for a missing or non-fresh entry. Other failures
// remain errors so callers can distinguish an outage from a cache miss.
func (c *Client) Get(ctx context.Context, key string, _ *GetOptions) (GetResult, error) {
	err := c.checkInitialized()
	if err != nil {
		return GetResult{}, err
	}
	target, err := c.itemURL(key)
	if err != nil {
		return GetResult{}, err
	}
	var result GetResult
	err = c.request(ctx, "get", http.MethodGet, target, nil, nil, func(res *http.Response) error {
		if res.StatusCode == http.StatusNotFound {
			return ErrNotFound
		}
		rErr := checkStatus("get", res.StatusCode)
		if rErr != nil {
			return rErr
		}
		// Like @vercel/functions, serve only explicitly fresh entries.
		if res.Header.Get("X-Vercel-Cache-State") != "fresh" {
			return ErrNotFound
		}

		// Each item in the cache is at most 2MB
		dec := json.NewDecoder(res.Body)
		rErr = dec.Decode(&result.Data)
		if rErr != nil {
			return fmt.Errorf("failed to read body as JSON: %w", rErr)
		}
		// Decode stops at the end of the first value. Like json.Unmarshal,
		// reject a body that continues after it.
		_, rErr = dec.Token()
		switch {
		case rErr == nil:
			return errors.New("failed to read body as JSON: unexpected data after the value")
		case !errors.Is(rErr, io.EOF):
			return fmt.Errorf("failed to read body as JSON: %w", rErr)
		}
		return nil
	})
	if err != nil {
		return GetResult{}, err
	}
	return result, nil
}

// SetOptions supplies metadata for a JSON entry.
type SetOptions struct {
	// TTLSeconds is the revalidation interval. Zero leaves the service default.
	TTLSeconds int64
	// Tags are shared across namespaces. They cannot contain commas.
	Tags []string
	// Name is the display name in cache observability. Empty omits it.
	Name string
}

// Set JSON-encodes value and replaces the entry at key.
func (c *Client) Set(ctx context.Context, key string, value any, options *SetOptions) error {
	err := c.checkInitialized()
	if err != nil {
		return err
	}
	target, err := c.itemURL(key)
	if err != nil {
		return err
	}
	var opts SetOptions
	if options != nil {
		opts = *options
	}
	if opts.TTLSeconds < 0 {
		return newValidationError("SetOptions.TTLSeconds", "must not be negative")
	}
	err = validateTags(opts.Tags, "SetOptions.Tags")
	if err != nil {
		return err
	}
	if !validHeaderValue(opts.Name) {
		return newValidationError("SetOptions.Name", "must be a valid HTTP header value")
	}
	body, err := encodeJSON(value)
	if err != nil {
		return err
	}
	headers := make(http.Header)
	headers.Set("Content-Type", "application/json")
	if opts.TTLSeconds > 0 {
		headers.Set("X-Vercel-Revalidate", strconv.FormatInt(opts.TTLSeconds, 10))
	}
	if len(opts.Tags) > 0 {
		headers.Set("X-Vercel-Cache-Tags", strings.Join(opts.Tags, ","))
	}
	if opts.Name != "" {
		headers.Set("X-Vercel-Cache-Item-Name", opts.Name)
	}
	return c.request(ctx, "set", http.MethodPost, target, headers, body, nil)
}

// encodeJSON is json.Marshal without HTML escaping: "<", ">", and "&" are
// stored as written, not as \u003c, \u003e, and \u0026.
func encodeJSON(value any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	err := enc.Encode(value)
	if err != nil {
		return nil, fmt.Errorf("failed to encode JSON: %w", err)
	}
	// Encode ends the value with a newline, which json.Marshal does not.
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// DeleteOptions configures Delete. It currently has no fields.
type DeleteOptions struct{}

// Delete removes an entry.
func (c *Client) Delete(ctx context.Context, key string, _ *DeleteOptions) error {
	err := c.checkInitialized()
	if err != nil {
		return err
	}
	target, err := c.itemURL(key)
	if err != nil {
		return err
	}
	return c.request(ctx, "delete", http.MethodDelete, target, nil, nil, nil)
}

// ExpireTagOptions configures ExpireTag. It currently has no fields.
type ExpireTagOptions struct{}

// ExpireTag requests expiration of entries matching any of tags, across all
// namespaces. Success means acceptance, not completion of global propagation.
func (c *Client) ExpireTag(ctx context.Context, tags []string, _ *ExpireTagOptions) error {
	err := c.checkInitialized()
	if err != nil {
		return err
	}
	if len(tags) == 0 {
		return newValidationError("tags", "must contain at least one tag")
	}
	err = validateTags(tags, "tags")
	if err != nil {
		return err
	}
	query := url.Values{"tags": {strings.Join(tags, ",")}}.Encode()
	return c.request(ctx, "expireTag", http.MethodPost, c.endpoint+"revalidate?"+query, nil, nil, nil)
}

func validateTags(tags []string, field string) error {
	for _, tag := range tags {
		if tag == "" || strings.TrimSpace(tag) != tag || strings.ContainsAny(tag, ",\t") || !validHeaderValue(tag) || !utf8.ValidString(tag) {
			return newValidationError(field, "must contain nonempty UTF-8 tags without commas, control characters, or surrounding whitespace")
		}
	}
	return nil
}
