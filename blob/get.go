package blob

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Get downloads a blob and buffers its content in memory
//
// A missing blob returns a *NotFoundError, and an If-None-Match hit returns ErrNotModified with metadata populated and no data
// A failure reading or closing the response also keeps the metadata, and any other error returns the zero value
func (c *Client) Get(ctx context.Context, urlOrPathname string, options *GetOptions) (GetResult, error) {
	// Start with the streaming form so both APIs share status and metadata handling
	stream, err := c.GetStream(ctx, urlOrPathname, options)
	result := GetResult{DownloadMetadata: stream.DownloadMetadata}
	if err != nil {
		return result, err
	}

	// Buffer only in the convenience method and always release the response body
	data, err := io.ReadAll(stream.Body)
	closeErr := stream.Body.Close()
	if err != nil {
		return result, fmt.Errorf("read blob: %w", err)
	}
	if closeErr != nil {
		return result, fmt.Errorf("close blob response: %w", closeErr)
	}
	result.Data = data

	return result, nil
}

// GetStream downloads a blob while leaving its response body open for the caller
//
// The caller closes the body, except when the error is ErrNotModified, which reports metadata without one
// Any other error returns the zero value
// The token is sent only for a private blob, so a private blob URL must use https
func (c *Client) GetStream(ctx context.Context, urlOrPathname string, options *GetOptions) (GetStreamResult, error) {
	// Resolve the token first because pathname addressing may need its embedded store ID
	if urlOrPathname == "" {
		return GetStreamResult{}, newValidationError("urlOrPathname", "URL or pathname is required")
	}
	config := optionsValue(options)
	token, err := c.token(ctx)
	if err != nil {
		return GetStreamResult{}, err
	}

	objectURL, pathname, access, err := c.objectURL(urlOrPathname, token)
	if err != nil {
		return GetStreamResult{}, err
	}

	// The cache parameter is only sent to skip the cache, so the service keeps its default otherwise
	requestURL := objectURL
	if config.SkipCache {
		requestURL, err = withoutCache(objectURL)
		if err != nil {
			return GetStreamResult{}, err
		}
	}

	// Direct downloads use the blob domain instead of the control-plane endpoint
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL, nil)
	if err != nil {
		return GetStreamResult{}, fmt.Errorf("create get request: %w", err)
	}
	if access == AccessPrivate {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("User-Agent", userAgent)
	if config.IfNoneMatch != "" {
		req.Header.Set("If-None-Match", config.IfNoneMatch)
	}
	// Caller headers are applied last, so they can replace anything the client set
	for name, values := range config.Headers {
		req.Header.Del(name)
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}

	res, err := c.httpClient.Do(req)
	if err != nil {
		ctxErr := ctx.Err()
		if ctxErr != nil {
			return GetStreamResult{}, fmt.Errorf("%w: %w", ErrRequestAborted, ctxErr)
		}
		return GetStreamResult{}, fmt.Errorf("get blob: %w", err)
	}

	// Classify every rejection, including a missing blob, so callers branch on errors rather than a nil result
	// Any 2xx succeeds as in @vercel/blob, which is what lets a Range header return 206 Partial Content
	if res.StatusCode != http.StatusNotModified && (res.StatusCode < http.StatusOK || res.StatusCode >= http.StatusMultipleChoices) {
		//nolint:errcheck // responseError consumes the body before this returns
		defer res.Body.Close()
		return GetStreamResult{}, responseError(res, errorDetail{target: urlOrPathname, storeID: c.storeID})
	}

	result := GetStreamResult{DownloadMetadata: downloadMetadata(objectURL, pathname, res)}

	// A conditional hit carries no body but still reports the ETag the caller matched against
	if res.StatusCode == http.StatusNotModified {
		//nolint:errcheck,gosec // G104: a 304 carries no body, so a close failure tells the caller nothing
		res.Body.Close()

		// Vercel Blob answers a revalidation without repeating the validator, and a 304 to a single one confirms it is current
		// A list or * only says that something matched, so it leaves the ETag unknown
		if result.ETag == "" && singleEntityTag(config.IfNoneMatch) {
			result.ETag = strings.TrimSpace(config.IfNoneMatch)
		}

		return result, ErrNotModified
	}
	result.Body = res.Body

	return result, nil
}

// withoutCache asks the object server to answer from origin instead of the object CDN
func withoutCache(objectURL string) (string, error) {
	parsed, err := url.Parse(objectURL)
	if err != nil {
		return "", fmt.Errorf("parse object URL: %w", err)
	}

	// The parameter names the cache, not the skip, so skipping it is the zero
	query := parsed.Query()
	query.Set("cache", "0")
	parsed.RawQuery = query.Encode()

	return parsed.String(), nil
}

// blobHostSuffix ends every object host, as in <store>.<access>.blob.vercel-storage.com
const blobHostSuffix = ".blob.vercel-storage.com"

// objectURL accepts only Vercel Blob URLs or constructs one from the configured store
//
// It also returns the blob's access, which decides whether the download carries the token
func (c *Client) objectURL(urlOrPathname string, token string) (string, string, Access, error) {
	// Full URLs retain their access domain and must point at Vercel Blob
	if isURL(urlOrPathname) {
		err := rejectDotSegments("urlOrPathname", urlOrPathname)
		if err != nil {
			return "", "", "", err
		}
		parsed, err := url.Parse(urlOrPathname)
		if err != nil {
			return "", "", "", newValidationError("urlOrPathname", fmt.Sprintf("parse blob URL: %v", err))
		}
		hostname := strings.ToLower(parsed.Hostname())
		if !strings.HasSuffix(hostname, blobHostSuffix) {
			return "", "", "", newValidationError("urlOrPathname", "URL does not point to a Vercel Blob store")
		}

		access := hostAccess(hostname, c.access)
		if access == AccessPrivate && parsed.Scheme != "https" {
			return "", "", "", newValidationError("urlOrPathname", "a private blob URL must use https, so that the token is never sent unencrypted")
		}

		return parsed.String(), strings.TrimPrefix(parsed.EscapedPath(), "/"), access, nil
	}

	// Pathname addressing derives the store from a read-write token when it was not configured explicitly
	err := validatePathname(urlOrPathname)
	if err != nil {
		return "", "", "", err
	}
	storeID := c.requestStoreID(token)
	if storeID == "" {
		return "", "", "", newValidationError("urlOrPathname", "a store ID is required when downloading by pathname, and the client's token names none")
	}

	host := storeID + "." + string(c.access) + blobHostSuffix
	return "https://" + host + "/" + escapePathname(urlOrPathname), urlOrPathname, c.access, nil
}

// hostAccess reads the access a lowercase blob host names, and falls back to the client's for a host that names none
func hostAccess(hostname string, fallback Access) Access {
	storeAndAccess := strings.TrimSuffix(hostname, blobHostSuffix)
	_, access, found := strings.Cut(storeAndAccess, ".")
	if !found {
		return fallback
	}

	switch Access(access) {
	case AccessPublic, AccessPrivate:
		return Access(access)
	default:
		return fallback
	}
}

// escapePathname escapes each segment as encodeURIComponent does, which is how the service builds the URLs it returns
func escapePathname(pathname string) string {
	segments := strings.Split(pathname, "/")
	for i, segment := range segments {
		segments[i] = escapeURIComponent(segment)
	}

	return strings.Join(segments, "/")
}

// escapeURIComponent percent-encodes every byte except ASCII letters, digits and -_.!~*'(), as JavaScript's encodeURIComponent does
func escapeURIComponent(value string) string {
	const hexDigits = "0123456789ABCDEF"

	var escaped strings.Builder
	escaped.Grow(len(value))
	for i := range len(value) {
		character := value[i]
		if isURIComponentUnreserved(character) {
			escaped.WriteByte(character)
			continue
		}
		escaped.WriteByte('%')
		escaped.WriteByte(hexDigits[character>>4])
		escaped.WriteByte(hexDigits[character&0x0F])
	}

	return escaped.String()
}

func isURIComponentUnreserved(character byte) bool {
	switch {
	case 'a' <= character && character <= 'z', 'A' <= character && character <= 'Z', '0' <= character && character <= '9':
		return true
	default:
		return strings.IndexByte("-_.!~*'()", character) >= 0
	}
}

// downloadMetadata derives metadata from the object response headers, leaving the body for GetStream to attach
func downloadMetadata(objectURL string, pathname string, res *http.Response) DownloadMetadata {
	// Download URLs differ only by a response-disposition parameter
	downloadURL, err := DownloadURL(objectURL)
	if err != nil {
		downloadURL = ""
	}

	// Missing headers get the values @vercel/blob reports, and a 304 has no content to size or type
	var (
		size        int64
		contentType string
	)
	if res.StatusCode != http.StatusNotModified {
		// Like net/http, reject a sign and any value too large for int64
		var parsedSize uint64
		parsedSize, err = strconv.ParseUint(res.Header.Get("Content-Length"), 10, 63)
		if err == nil {
			size = int64(parsedSize)
		}

		contentType = res.Header.Get("Content-Type")
		if contentType == "" {
			contentType = "application/octet-stream"
		}
	}

	uploadedAt, err := http.ParseTime(res.Header.Get("Last-Modified"))
	if err != nil {
		uploadedAt = time.Now()
	}

	return DownloadMetadata{
		Blob: Blob{
			URL:         objectURL,
			DownloadURL: downloadURL,
			Pathname:    pathname,
			ETag:        res.Header.Get("ETag"),
		},
		Size:               size,
		ContentType:        contentType,
		ContentDisposition: res.Header.Get("Content-Disposition"),
		CacheControl:       res.Header.Get("Cache-Control"),
		UploadedAt:         uploadedAt,
		Headers:            res.Header.Clone(),
	}
}

// singleEntityTag reports whether an If-None-Match value names exactly one entity tag rather than a list or *
//
// An entity tag may itself contain a comma, so only a comma outside quotes separates two of them
func singleEntityTag(value string) bool {
	value = strings.TrimSpace(value)
	if value == "" || value == "*" {
		return false
	}

	quoted := false
	for _, character := range value {
		switch character {
		case '"':
			quoted = !quoted
		case ',':
			if !quoted {
				return false
			}
		}
	}

	return true
}
