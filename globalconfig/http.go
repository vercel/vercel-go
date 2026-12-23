package globalconfig

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"runtime/debug"
	"strconv"
	"strings"
	"time"
)

var errInvalidJSON = errors.New("globalconfig: invalid JSON response")

const modulePath = "github.com/vercel/vercel-go/globalconfig"

var sdkIdentity = modulePath + "@" + moduleVersion()

func moduleVersion() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		if info.Main.Path == modulePath && info.Main.Version != "" && info.Main.Version != "(devel)" {
			return info.Main.Version
		}
		for _, dependency := range info.Deps {
			if dependency.Path == modulePath && dependency.Version != "" && dependency.Version != "(devel)" {
				return dependency.Version
			}
		}
	}
	return "devel"
}

func itemPath(key string) string {
	escaped := url.PathEscape(key)
	if escaped == "." || escaped == ".." {
		escaped = strings.ReplaceAll(escaped, ".", "%2E")
	}
	return "/item/" + escaped
}

type requestError struct{ cause error }

func (e *requestError) Error() string { return "globalconfig: request failed" }
func (e *requestError) Unwrap() error { return e.cause }

type wireResponse struct {
	body   []byte
	digest string
}

func (s *clientState) fetch(ctx context.Context, method, operation, path string, keys []string, options *ReadOptions, item bool, validate func([]byte) error) (wireResponse, error) {
	var targetBuilder strings.Builder
	targetBuilder.WriteString(s.base)
	targetBuilder.WriteString(path)
	targetBuilder.WriteString("?version=")
	targetBuilder.WriteString(url.QueryEscape(s.version))
	for _, key := range keys {
		targetBuilder.WriteString("&key=")
		targetBuilder.WriteString(url.QueryEscape(key))
	}
	target := targetBuilder.String()
	req, err := http.NewRequestWithContext(ctx, method, target, nil)
	if err != nil {
		return wireResponse{}, &ValidationError{Field: "request"}
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("X-Edge-Config-Sdk", sdkIdentity)
	if s.environment != "" {
		req.Header.Set("X-Edge-Config-Vercel-Env", s.environment)
	}
	if s.stale > 0 {
		req.Header.Set("Cache-Control", "stale-if-error="+strconv.FormatInt(int64(s.stale/time.Second), 10))
	}
	if options != nil && options.ConsistentRead {
		req.Header.Set("X-Edge-Config-Min-Updated-At", "9007199254740991")
	}
	previous, flight := s.cache.begin(target)
	defer s.cache.end(target, flight)
	if method == http.MethodGet {
		if previous != nil {
			req.Header.Set("If-None-Match", previous.etag)
		}
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if method == http.MethodGet && ctx.Err() == nil {
			if cached, ok := s.cache.stale(target, previous, s.stale); ok {
				return cached, nil
			}
		}
		return wireResponse{}, &requestError{cause: err}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotModified && method == http.MethodGet {
		if cached, ok := s.cache.revalidate(target, previous, flight); ok {
			return cached, nil
		}
		return wireResponse{}, &APIError{Operation: operation, StatusCode: resp.StatusCode}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		eligible := resp.StatusCode == http.StatusInternalServerError || resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusGatewayTimeout
		if eligible && method == http.MethodGet && ctx.Err() == nil {
			if cached, ok := s.cache.stale(target, previous, s.stale); ok {
				return cached, nil
			}
		} else if !eligible {
			s.cache.invalidate(target, flight)
		}
		if item && resp.StatusCode == http.StatusNotFound {
			if _, ok := resp.Header[http.CanonicalHeaderKey("x-edge-config-digest")]; ok {
				return wireResponse{}, ErrNotFound
			}
		}
		return wireResponse{}, &APIError{Operation: operation, StatusCode: resp.StatusCode}
	}
	if method == http.MethodHead {
		return wireResponse{}, nil
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		if ctx.Err() == nil {
			if cached, ok := s.cache.stale(target, previous, s.stale); ok {
				return cached, nil
			}
		}
		return wireResponse{}, &requestError{cause: err}
	}
	err = validate(body)
	if err != nil {
		s.cache.invalidate(target, flight)
		return wireResponse{}, err
	}
	digest := resp.Header.Get("X-Edge-Config-Digest")
	s.cache.replaceIfUnchanged(target, previous, flight, body, resp.Header.Get("ETag"), digest)
	return wireResponse{body: body, digest: digest}, nil
}
