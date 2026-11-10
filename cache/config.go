package cache

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
)

type connectionConfig struct {
	endpoint string
	headers  http.Header
}

func parseConnection(endpoint string, rawHeaders []byte, endpointField, headersField string) (connectionConfig, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u == nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.Opaque != "" {
		return connectionConfig{}, invalid(endpointField, "must be an absolute HTTP(S) URL")
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(endpoint, "#") {
		return connectionConfig{}, invalid(endpointField, "must not contain user info, query, or fragment")
	}
	// Decode values separately: encoding/json accepts null into a string, but
	// runtime headers must contain actual strings.
	var raw map[string]json.RawMessage
	err = json.Unmarshal(rawHeaders, &raw)
	if err != nil || raw == nil {
		return connectionConfig{}, invalid(headersField, "must be a JSON object of strings")
	}
	headers := make(http.Header, len(raw))
	for name, value := range raw {
		var s string
		if len(value) == 0 || value[0] != '"' || json.Unmarshal(value, &s) != nil || !validHeaderName(name) || !validHeaderValue(s) {
			return connectionConfig{}, invalid(headersField, "must contain valid HTTP header names and string values")
		}
		canonical := http.CanonicalHeaderKey(name)
		if _, exists := headers[canonical]; exists {
			return connectionConfig{}, invalid(headersField, "contains duplicate case-insensitive header names")
		}
		headers.Set(name, s)
	}
	return connectionConfig{endpoint: strings.TrimRight(endpoint, "/") + "/", headers: headers}, nil
}

func (c *Client) connection() (connectionConfig, error) {
	if c.configFile == "" {
		return connectionConfig{endpoint: c.endpoint, headers: c.headers}, nil
	}
	data, err := os.ReadFile(c.configFile)
	if err != nil {
		return connectionConfig{}, fmt.Errorf("runtime cache: read RUNTIME_CACHE_CONFIG_FILE: %w", err)
	}
	var raw struct {
		Endpoint string          `json:"endpoint"`
		Headers  json.RawMessage `json:"headers"`
	}
	err = json.Unmarshal(data, &raw)
	if err != nil {
		return connectionConfig{}, invalid("RUNTIME_CACHE_CONFIG_FILE", "must contain a JSON object with endpoint and headers")
	}
	config, err := parseConnection(raw.Endpoint, raw.Headers, "RUNTIME_CACHE_CONFIG_FILE.endpoint", "RUNTIME_CACHE_CONFIG_FILE.headers")
	if err != nil {
		return connectionConfig{}, err
	}
	// File credentials come from the Functions connection headers. Like the
	// managed SDK bridges, select Runtime Cache rather than framework data cache.
	config.headers.Set("X-Vercel-Internal-Sc-Client-Origin", "RUNTIME_CACHE")
	config.headers.Set("X-Vercel-Internal-Sc-Client-Name", "RUNTIME_CACHE")
	return config, nil
}
