package blob

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"
)

// Put uploads an in-memory blob
func (c *Client) Put(ctx context.Context, pathname string, body []byte, options *PutOptions) (PutResult, error) {
	return c.put(ctx, pathname, uploadBody{data: body}, newPutConfig(options))
}

// PutStream uploads a blob from a reader without buffering the full body
func (c *Client) PutStream(ctx context.Context, pathname string, body io.Reader, options *PutOptions) (PutResult, error) {
	if body == nil {
		return PutResult{}, newValidationError("body", "body is required")
	}

	return c.put(ctx, pathname, uploadBody{stream: body}, newPutConfig(options))
}

// uploadBody holds bytes, which a retry can send again, or a stream, which can only be read once
type uploadBody struct {
	data   []byte
	stream io.Reader
}

func (b uploadBody) open() io.Reader {
	if b.stream != nil {
		return b.stream
	}

	return bytes.NewReader(b.data)
}

func (b uploadBody) length() int64 {
	if b.stream != nil {
		return -1
	}

	return int64(len(b.data))
}

// newUploadRequest builds a request that sends body and reports its progress, and that a retry can send again when body is in memory
func (c *Client) newUploadRequest(ctx context.Context, method string, path string, body uploadBody, onUploadProgress func(UploadProgress)) (*http.Request, *progressReader, error) {
	length := body.length()
	progress := newProgressReader(body.open(), length, onUploadProgress)
	req, err := c.newAPIRequest(ctx, method, path, progress)
	if err != nil {
		return nil, nil, err
	}
	if length >= 0 {
		req.ContentLength = length
		req.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(progress.restart(bytes.NewReader(body.data))), nil
		}
	}

	return req, progress, nil
}

// put selects a bounded multipart transfer only when the caller requests it
func (c *Client) put(ctx context.Context, pathname string, body uploadBody, config writeConfig) (PutResult, error) {
	// Validate the shared write contract before consuming any body bytes
	err := validateWrite(pathname, &config, false)
	if err != nil {
		return PutResult{}, err
	}

	// Multipart mode limits memory while retaining support for unknown-length streams
	if config.multipart {
		return c.putMultipart(ctx, pathname, body.open(), body.length(), config)
	}

	return c.putSingle(ctx, pathname, body, config)
}

// putSingle sends one control-plane upload request
func (c *Client) putSingle(ctx context.Context, pathname string, body uploadBody, config writeConfig) (PutResult, error) {
	// Keep the pathname in the query so every byte of the reader remains object content
	query := url.Values{"pathname": []string{pathname}}
	req, progress, err := c.newUploadRequest(ctx, http.MethodPut, "?"+query.Encode(), body, config.onUploadProgress)
	if err != nil {
		return PutResult{}, err
	}

	// Encode only explicitly selected optional behavior and let the service own its defaults
	c.setWriteHeaders(req.Header, &config)

	var result PutResult
	err = c.do(req, &result, errorDetail{target: pathname, ifMatch: config.ifMatch})
	if err != nil {
		return PutResult{}, err
	}
	progress.complete()

	return result, nil
}

// Copy creates a blob from an existing Vercel Blob URL
//
// The service replaces an existing destination whether or not overwriting was requested, unlike Put, which is why CopyOptions has no AllowOverwrite field
func (c *Client) Copy(ctx context.Context, fromURL string, pathname string, options *CopyOptions) (CopyResult, error) {
	// A copy always overwrites, so a conditional copy needs no explicit overwrite permission
	config := newCopyConfig(options)
	err := validateWrite(pathname, &config, true)
	if err != nil {
		return CopyResult{}, err
	}
	if fromURL == "" {
		return CopyResult{}, newValidationError("fromURL", "source URL is required")
	}

	query := url.Values{
		"pathname": []string{pathname},
		"fromUrl":  []string{fromURL},
	}
	req, err := c.newAPIRequest(ctx, http.MethodPut, "?"+query.Encode(), nil)
	if err != nil {
		return CopyResult{}, err
	}

	// Conditional copy uses the same write headers as a normal upload
	c.setWriteHeaders(req.Header, &config)

	var result CopyResult
	err = c.do(req, &result, errorDetail{target: pathname, ifMatch: config.ifMatch})
	if err != nil {
		return CopyResult{}, err
	}

	return result, nil
}

// CreateFolder creates the zero-byte marker used by folded listings
func (c *Client) CreateFolder(ctx context.Context, pathname string, options *CreateFolderOptions) (CreateFolderResult, error) { //revive:disable-line:unused-parameter
	if pathname == "" {
		return CreateFolderResult{}, newValidationError("pathname", "pathname is required")
	}
	if pathname[len(pathname)-1] != '/' {
		pathname += "/"
	}
	err := validatePathname(pathname)
	if err != nil {
		return CreateFolderResult{}, err
	}

	query := url.Values{"pathname": []string{pathname}}
	req, err := c.newAPIRequest(ctx, http.MethodPut, "?"+query.Encode(), nil)
	if err != nil {
		return CreateFolderResult{}, err
	}
	req.Header.Set("X-Vercel-Blob-Access", string(c.access))

	// A folder marker has to land on the exact pathname it was given, so the suffix is always refused
	req.Header.Set("X-Add-Random-Suffix", "0")

	var result CreateFolderResult
	err = c.do(req, &result, errorDetail{target: pathname})
	if err != nil {
		return CreateFolderResult{}, err
	}

	return result, nil
}

// validateWrite catches contradictory options before a body stream is consumed
//
// overwriteImplied marks an operation the service replaces regardless, where IfMatch stands on its own
func validateWrite(pathname string, config *writeConfig, overwriteImplied bool) error {
	err := validatePathname(pathname)
	if err != nil {
		return err
	}

	// Zero is the default that sends no header, and the service rejects any positive value under one minute
	if config.cacheControlMaxAge < 0 || (config.cacheControlMaxAge > 0 && config.cacheControlMaxAge < time.Minute) {
		return newValidationError(config.options+".CacheControlMaxAge", "CacheControlMaxAge must be zero or at least one minute")
	}

	// A value outside the declared constants would send no header and silently fall back to the service default
	if !config.addRandomSuffix.valid() {
		return newValidationError(config.options+".AddRandomSuffix", "AddRandomSuffix must be RandomSuffixDefault, RandomSuffixEnabled, or RandomSuffixDisabled")
	}
	if !config.allowOverwrite.valid() {
		return newValidationError(config.options+".AllowOverwrite", "AllowOverwrite must be OverwriteDefault, OverwriteAllow, or OverwriteDeny")
	}

	// A conditional replacement cannot create a new pathname, so it needs permission to replace one
	if config.ifMatch != "" && !overwriteImplied && config.allowOverwrite != OverwriteAllow {
		return newValidationError(config.options+".IfMatch", "IfMatch requires AllowOverwrite set to OverwriteAllow")
	}

	return nil
}

// setWriteHeaders translates selected options into the optional Blob request headers
//
// A field left at its zero value sends no header at all, which leaves the default to the service
func (c *Client) setWriteHeaders(headers http.Header, config *writeConfig) {
	// Access is always explicit because it selects the destination store class
	headers.Set("X-Vercel-Blob-Access", string(c.access))

	if config.contentType != "" {
		headers.Set("X-Content-Type", config.contentType)
	}
	if config.cacheControlMaxAge > 0 {
		headers.Set("X-Cache-Control-Max-Age", strconv.Itoa(cacheControlSeconds(config.cacheControlMaxAge)))
	}
	randomSuffix, send := config.addRandomSuffix.header()
	if send {
		headers.Set("X-Add-Random-Suffix", randomSuffix)
	}
	allowOverwrite, send := config.allowOverwrite.header()
	if send {
		headers.Set("X-Allow-Overwrite", allowOverwrite)
	}
	if config.ifMatch != "" {
		headers.Set("X-If-Match", config.ifMatch)
	}
}

// boolHeader matches the numeric boolean encoding used by @vercel/blob
func boolHeader(value bool) string {
	if value {
		return "1"
	}

	return "0"
}

// cacheControlSeconds converts a max age to the whole seconds the wire format uses
func cacheControlSeconds(maxAge time.Duration) int {
	return int(maxAge / time.Second)
}

// progressReader reports the bytes a transport consumes from an upload body in one attempt to send it
type progressReader struct {
	reader  io.Reader
	attempt int
	state   *progressState
}

// progressState is the progress of one upload across its attempts
//
// A transport may keep reading a body after its response arrives, so the lock keeps callbacks from overlapping, an abandoned attempt's reads don't count, and completed silences reads after 100 percent
type progressState struct {
	total    int64
	callback func(UploadProgress)

	lock      sync.Mutex
	attempt   int
	loaded    int64
	completed bool
}

// newProgressReader emits the initial event before the transport starts consuming the body
func newProgressReader(reader io.Reader, total int64, callback func(UploadProgress)) *progressReader {
	state := &progressState{total: total, callback: callback}
	if callback != nil {
		initialTotal := max(total, 0)
		callback(UploadProgress{Loaded: 0, Total: initialTotal, Percentage: 0})
	}

	return &progressReader{reader: reader, state: state}
}

// restart returns the reader for a retry, whose progress starts again from zero
func (r *progressReader) restart(reader io.Reader) *progressReader {
	r.state.lock.Lock()
	defer r.state.lock.Unlock()

	r.state.attempt++
	r.state.loaded = 0

	return &progressReader{reader: reader, attempt: r.state.attempt, state: r.state}
}

// Read reports intermediate events while reserving 100 percent for a successful response
func (r *progressReader) Read(buffer []byte) (int, error) {
	readCount, err := r.reader.Read(buffer)
	if readCount > 0 && r.state.callback != nil {
		r.state.report(r.attempt, int64(readCount))
	}

	//nolint:wrapcheck // Reader errors must preserve io.Reader sentinel semantics
	return readCount, err
}

// complete emits the final event only after Vercel accepts the upload
func (r *progressReader) complete() {
	r.state.complete()
}

// report counts bytes the transport read and emits an intermediate event
func (s *progressState) report(attempt int, readCount int64) {
	s.lock.Lock()
	defer s.lock.Unlock()

	if attempt != s.attempt {
		return
	}
	s.loaded += readCount
	if s.completed {
		return
	}

	progress := UploadProgress{
		Loaded: s.loaded,
	}
	if s.total > 0 {
		progress.Total = s.total
		progress.Percentage = float64(s.loaded) / float64(s.total) * 100
	}
	if progress.Percentage < 100 {
		s.callback(progress)
	}
}

// complete emits the final event, reporting the bytes read so far as @vercel/blob does
func (s *progressState) complete() {
	if s.callback == nil {
		return
	}

	s.lock.Lock()
	defer s.lock.Unlock()

	s.completed = true
	s.callback(UploadProgress{Loaded: s.loaded, Total: s.loaded, Percentage: 100})
}

// DownloadURL adds Vercel's attachment response parameter to a blob URL
func DownloadURL(blobURL string) (string, error) {
	// Preserve existing query parameters while replacing any earlier download value
	parsed, err := url.Parse(blobURL)
	if err != nil {
		return "", newValidationError("blobURL", fmt.Sprintf("parse blob URL: %v", err))
	}
	if parsed.Scheme == "" || parsed.Host == "" {
		return "", newValidationError("blobURL", "blob URL must be absolute")
	}
	query := parsed.Query()
	query.Set("download", "1")
	parsed.RawQuery = query.Encode()

	return parsed.String(), nil
}
