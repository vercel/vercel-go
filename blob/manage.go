package blob

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"net/http"
	"net/url"
	"slices"
	"strconv"
)

// Head returns blob metadata from the control-plane API
func (c *Client) Head(ctx context.Context, urlOrPathname string, options *HeadOptions) (HeadResult, error) { //revive:disable-line:unused-parameter
	if urlOrPathname == "" {
		return HeadResult{}, newValidationError("urlOrPathname", "URL or pathname is required")
	}
	err := rejectDotSegments("urlOrPathname", urlOrPathname)
	if err != nil {
		return HeadResult{}, err
	}

	// Metadata lookup uses the API so it does not populate the object CDN cache
	query := url.Values{"url": []string{urlOrPathname}}
	req, err := c.newAPIRequest(ctx, http.MethodGet, "?"+query.Encode(), nil)
	if err != nil {
		return HeadResult{}, err
	}

	var result HeadResult
	err = c.do(req, &result, errorDetail{target: urlOrPathname})
	if err != nil {
		return HeadResult{}, err
	}

	return result, nil
}

// List returns one page of blobs and optionally folded folders
func (c *Client) List(ctx context.Context, options *ListOptions) (ListResult, error) {
	return c.list(ctx, newListConfig(options))
}

// ListAll iterates every matching blob, requesting the next page as the caller consumes the current one
//
// It follows the cursor itself, and a folded listing still needs List to reach the folder names
func (c *Client) ListAll(ctx context.Context, options *ListAllOptions) iter.Seq2[Info, error] {
	return func(yield func(Info, error) bool) {
		config := newListAllConfig(options)

		for {
			result, err := c.list(ctx, config)
			if err != nil {
				yield(Info{}, err)
				return
			}

			for _, blob := range result.Blobs {
				ok := yield(blob, nil)
				if !ok {
					return
				}
			}

			// A page without a cursor ends the listing even when the service still reports more
			if !result.HasMore || result.Cursor == "" {
				return
			}
			config.cursor = result.Cursor
		}
	}
}

// list requests one page against an already collected configuration
func (c *Client) list(ctx context.Context, config listConfig) (ListResult, error) {
	// Reject values that would otherwise be interpreted differently by the service
	if config.limit < 0 {
		return ListResult{}, newValidationError(config.options+".Limit", "list limit cannot be negative")
	}
	if config.mode != "" && config.mode != ListModeExpanded && config.mode != ListModeFolded {
		return ListResult{}, newValidationError(config.options+".Mode", `list mode must be "expanded" or "folded"`)
	}

	query := make(url.Values)
	if config.limit > 0 {
		query.Set("limit", strconv.Itoa(config.limit))
	}
	if config.prefix != "" {
		query.Set("prefix", config.prefix)
	}
	if config.cursor != "" {
		query.Set("cursor", config.cursor)
	}
	if config.mode != "" {
		query.Set("mode", string(config.mode))
	}

	var path string
	encodedQuery := query.Encode()
	if encodedQuery != "" {
		path = "?" + encodedQuery
	}
	req, err := c.newAPIRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return ListResult{}, err
	}

	var result ListResult
	err = c.do(req, &result, errorDetail{target: config.prefix})
	if err != nil {
		return ListResult{}, err
	}
	if result.Blobs == nil {
		result.Blobs = []Info{}
	}
	if config.mode == ListModeFolded && result.Folders == nil {
		result.Folders = []string{}
	}

	return result, nil
}

// Delete removes one blob by URL or pathname
func (c *Client) Delete(ctx context.Context, urlOrPathname string, options *DeleteOptions) error {
	if urlOrPathname == "" {
		return newValidationError("urlOrPathname", "URL or pathname is required")
	}
	err := rejectDotSegments("urlOrPathname", urlOrPathname)
	if err != nil {
		return err
	}

	// Only a single deletion takes an ETag, because the API accepts one for the whole request
	config := optionsValue(options)
	return c.deleteMany(ctx, []string{urlOrPathname}, config.IfMatch)
}

// DeleteMany removes multiple blobs in one request
func (c *Client) DeleteMany(ctx context.Context, urlsOrPathnames []string, options *DeleteManyOptions) error { //revive:disable-line:unused-parameter
	return c.deleteMany(ctx, urlsOrPathnames, "")
}

// deleteMany sends one deletion request, guarded by ifMatch when Delete passes one for its single target
func (c *Client) deleteMany(ctx context.Context, urlsOrPathnames []string, ifMatch string) error {
	// Reject a request the service could not apply to every target
	if len(urlsOrPathnames) == 0 {
		return newValidationError("urlsOrPathnames", "at least one URL or pathname is required")
	}
	if slices.Contains(urlsOrPathnames, "") {
		return newValidationError("urlsOrPathnames", "URL or pathname cannot be empty")
	}
	for _, urlOrPathname := range urlsOrPathnames {
		err := rejectDotSegments("urlsOrPathnames", urlOrPathname)
		if err != nil {
			return err
		}
	}

	// Encode all targets as one JSON document to match @vercel/blob del
	payload, err := json.Marshal(struct {
		URLs []string `json:"urls"`
	}{
		URLs: urlsOrPathnames,
	})
	if err != nil {
		return fmt.Errorf("encode delete request: %w", err)
	}
	req, err := c.newAPIRequest(ctx, http.MethodPost, "/delete", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if ifMatch != "" {
		req.Header.Set("X-If-Match", ifMatch)
	}

	// A single target names itself in an error, while a batch has no one blob to blame
	detail := errorDetail{ifMatch: ifMatch}
	if len(urlsOrPathnames) == 1 {
		detail.target = urlsOrPathnames[0]
	}
	err = c.do(req, nil, detail)
	if err != nil {
		return err
	}

	return nil
}
