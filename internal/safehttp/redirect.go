package safehttp

import (
	"context"
	"net/http"
	"strings"
)

type initialStreamKey struct{}

func hasBody(req *http.Request) bool {
	return req.Body != nil && req.Body != http.NoBody
}

// Validate Location before net/http parses it or asks GetBody for a replay.
func (t *policyTransport) checkResponse(resp *http.Response) error {
	if resp.StatusCode == http.StatusSwitchingProtocols {
		return ErrBlocked
	}
	if t.skipRedirects {
		return nil
	}
	prev := resp.Request
	switch resp.StatusCode {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther:
	case http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		if hasBody(prev) && prev.GetBody == nil || prev.Context().Value(initialStreamKey{}) != nil {
			return nil // net/http returns the original response with its body open.
		}
	default:
		return nil
	}
	locations := resp.Header.Values("Location")
	if len(locations) != 1 || locations[0] == "" || strings.ContainsAny(locations[0], " \t") {
		return ErrInvalidRedirect
	}
	_, err := prev.URL.Parse(locations[0])
	if err != nil {
		return ErrInvalidRedirect
	}
	return nil
}

func (t *policyTransport) checkRedirect(req *http.Request, via []*http.Request) error {
	if t.skipRedirects {
		// net/http may already have created a replay body for a 307/308.
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return http.ErrUseLastResponse
	}
	if len(via) > t.maxRedirects {
		return ErrTooManyRedirects
	}
	// net/http tests the initial body for 307/308 eligibility even after a
	// prior hop dropped it. Don't reject a Location it won't try to follow.
	if hasBody(via[0]) && via[0].GetBody == nil {
		*req = *req.WithContext(context.WithValue(req.Context(), initialStreamKey{}, true))
	}
	prev := req.Response.Request
	from, _ := parseOrigin(prev.URL) // Already validated before sending.
	to, err := parseOrigin(req.URL)
	if err != nil || from.scheme == "https" && to.scheme == "http" {
		return ErrBlocked
	}
	// net/http copies the initial headers on each hop. Start from the previous
	// wire request instead so discarded credentials and content stay discarded.
	headers := prev.Header.Clone()
	if from != to {
		if hasBody(req) {
			return ErrBlocked
		}
		headers.Del("Authorization")
	}
	switch req.Response.StatusCode {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther:
		headers.Del("Content-Type")
	}
	req.Header = headers //nolint:gosec // G119: only filtered headers survive, without credentials across origins.
	return nil
}
