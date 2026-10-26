package blob

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
)

const multipartPartSize = 8 << 20 // 8MB

// MultipartUploader binds a pathname and upload policy to a multipart upload ID
type MultipartUploader struct {
	client   *Client
	pathname string
	config   writeConfig
	upload   MultipartUpload
}

// NewMultipartUploader starts a multipart upload and returns an uploader bound to its identifiers
func (c *Client) NewMultipartUploader(ctx context.Context, pathname string, options *MultipartOptions) (*MultipartUploader, error) {
	// Validate before allocating a server-side upload that could not be used
	config := newMultipartConfig(options)
	err := validateWrite(pathname, &config, false)
	if err != nil {
		return nil, err
	}

	upload, err := c.createMultipartUpload(ctx, pathname, &config)
	if err != nil {
		return nil, err
	}

	return &MultipartUploader{
		client:   c,
		pathname: pathname,
		config:   config,
		upload:   upload,
	}, nil
}

// ResumeMultipartUploader rebinds an upload that was started earlier, possibly by another process
func (c *Client) ResumeMultipartUploader(pathname string, upload MultipartUpload, options *MultipartOptions) (*MultipartUploader, error) {
	// Reject identifiers no part could attach to before handing back an uploader bound to them
	config := newMultipartConfig(options)
	err := validateWrite(pathname, &config, false)
	if err != nil {
		return nil, err
	}
	err = validateUpload(upload)
	if err != nil {
		return nil, err
	}

	return &MultipartUploader{
		client:   c,
		pathname: pathname,
		config:   config,
		upload:   upload,
	}, nil
}

// Upload returns the identifiers ResumeMultipartUploader can take back
func (u *MultipartUploader) Upload() MultipartUpload {
	return u.upload
}

// UploadPart uploads one in-memory part
func (u *MultipartUploader) UploadPart(ctx context.Context, partNumber int, body []byte) (UploadPartResult, error) {
	reader := bytes.NewReader(body)
	part, err := u.client.uploadPart(ctx, u.pathname, u.upload, partNumber, reader, int64(len(body)), &u.config)
	if err != nil {
		return UploadPartResult{}, err
	}

	return UploadPartResult{UploadedPart: part}, nil
}

// UploadPartStream uploads one part from a reader
func (u *MultipartUploader) UploadPartStream(ctx context.Context, partNumber int, body io.Reader) (UploadPartResult, error) {
	if body == nil {
		return UploadPartResult{}, newValidationError("body", "part body is required")
	}

	part, err := u.client.uploadPart(ctx, u.pathname, u.upload, partNumber, body, -1, &u.config)
	if err != nil {
		return UploadPartResult{}, err
	}

	return UploadPartResult{UploadedPart: part}, nil
}

// Complete commits the supplied parts into one blob
func (u *MultipartUploader) Complete(ctx context.Context, parts []UploadedPart) (CompleteResult, error) {
	result, err := u.client.completeMultipartUpload(ctx, u.pathname, u.upload, parts, &u.config)
	if err != nil {
		return CompleteResult{}, err
	}

	return result, nil
}

// createMultipartUpload asks the service for the identifiers the parts attach to
func (c *Client) createMultipartUpload(ctx context.Context, pathname string, config *writeConfig) (MultipartUpload, error) {
	query := url.Values{"pathname": []string{pathname}}
	req, err := c.newAPIRequest(ctx, http.MethodPost, "/mpu?"+query.Encode(), nil)
	if err != nil {
		return MultipartUpload{}, err
	}
	req.Header.Set("X-Mpu-Action", "create")
	c.setWriteHeaders(req.Header, config)

	var result MultipartUpload
	err = c.do(req, &result, errorDetail{target: pathname, ifMatch: config.ifMatch})
	if err != nil {
		return MultipartUpload{}, err
	}

	return result, nil
}

// uploadPart sends one body into an existing multipart upload
func (c *Client) uploadPart(ctx context.Context, pathname string, upload MultipartUpload, partNumber int, body io.Reader, contentLength int64, config *writeConfig) (UploadedPart, error) {
	// All three identifiers are needed to prevent a part from landing in another upload
	err := validateUpload(upload)
	if err != nil {
		return UploadedPart{}, err
	}
	if partNumber <= 0 {
		return UploadedPart{}, newValidationError("partNumber", "multipart part number must be positive")
	}

	// A conditional replacement is settled when the upload is created and completed, not while parts are in flight
	partConfig := *config
	partConfig.ifMatch = ""

	progress := newProgressReader(body, contentLength, partConfig.onUploadProgress)
	query := url.Values{"pathname": []string{pathname}}
	req, err := c.newAPIRequest(ctx, http.MethodPost, "/mpu?"+query.Encode(), progress)
	if err != nil {
		return UploadedPart{}, err
	}
	if contentLength >= 0 {
		req.ContentLength = contentLength
	}

	req.Header.Set("X-Mpu-Action", "upload")
	req.Header.Set("X-Mpu-Upload-Id", upload.UploadID)
	req.Header.Set("X-Mpu-Key", url.QueryEscape(upload.Key))
	req.Header.Set("X-Mpu-Part-Number", strconv.Itoa(partNumber))
	c.setWriteHeaders(req.Header, &partConfig)

	var response struct {
		ETag string `json:"etag"`
	}
	err = c.do(req, &response, errorDetail{target: pathname})
	if err != nil {
		return UploadedPart{}, err
	}
	progress.complete()

	return UploadedPart{
		PartNumber: partNumber,
		ETag:       response.ETag,
	}, nil
}

// completeMultipartUpload commits uploaded parts into one blob
func (c *Client) completeMultipartUpload(ctx context.Context, pathname string, upload MultipartUpload, parts []UploadedPart, config *writeConfig) (CompleteResult, error) {
	// Completion is irreversible for this upload ID, so reject incomplete identifiers locally
	err := validateUpload(upload)
	if err != nil {
		return CompleteResult{}, err
	}
	err = validateParts(parts)
	if err != nil {
		return CompleteResult{}, err
	}

	payload, err := json.Marshal(parts)
	if err != nil {
		return CompleteResult{}, fmt.Errorf("encode multipart completion: %w", err)
	}

	query := url.Values{
		"pathname": []string{pathname},
	}
	req, err := c.newAPIRequest(ctx, http.MethodPost, "/mpu?"+query.Encode(), bytes.NewReader(payload))
	if err != nil {
		return CompleteResult{}, err
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Mpu-Action", "complete")
	req.Header.Set("X-Mpu-Upload-Id", upload.UploadID)
	req.Header.Set("X-Mpu-Key", url.QueryEscape(upload.Key))
	c.setWriteHeaders(req.Header, config)

	var result CompleteResult
	err = c.do(req, &result, errorDetail{target: pathname, ifMatch: config.ifMatch})
	if err != nil {
		return CompleteResult{}, err
	}

	return result, nil
}

// putMultipart streams fixed-size parts sequentially so memory stays bounded independently of body size
func (c *Client) putMultipart(ctx context.Context, pathname string, body io.Reader, contentLength int64, config writeConfig) (PutResult, error) {
	// Track the source stream as a whole while individual part requests remain implementation details
	progress := newProgressReader(body, contentLength, config.onUploadProgress)
	body = progress
	partConfig := config
	partConfig.onUploadProgress = nil

	// Bind one uploader so every request carries the same upload identifiers
	uploader, err := c.newMultipartUploader(ctx, pathname, partConfig)
	if err != nil {
		return PutResult{}, err
	}

	buffer := make([]byte, multipartPartSize)
	parts := make([]UploadedPart, 0, 1)
	for partNumber := 1; ; partNumber++ {
		// Stop before consuming another non-repeatable part after cancellation
		ctxErr := ctx.Err()
		if ctxErr != nil {
			return PutResult{}, fmt.Errorf("%w: %w", ErrRequestAborted, ctxErr)
		}

		readCount, readErr := io.ReadFull(body, buffer)
		if readErr != nil && readErr != io.EOF && readErr != io.ErrUnexpectedEOF {
			return PutResult{}, fmt.Errorf("read multipart body: %w", readErr)
		}

		// An empty body still needs one part while EOF after prior data ends the upload
		if readCount == 0 && len(parts) > 0 {
			break
		}

		var part UploadPartResult
		part, err = uploader.UploadPart(ctx, partNumber, buffer[:readCount])
		if err != nil {
			return PutResult{}, err
		}

		parts = append(parts, part.UploadedPart)
		if readErr == io.EOF || readErr == io.ErrUnexpectedEOF {
			break
		}
	}

	completed, err := uploader.Complete(ctx, parts)
	if err != nil {
		return PutResult{}, err
	}
	progress.complete()

	//nolint:staticcheck // S1016: the results are mapped field by field, so the two layouts stay free to diverge
	return PutResult{
		Blob:               completed.Blob,
		ContentType:        completed.ContentType,
		ContentDisposition: completed.ContentDisposition,
	}, nil
}

// newMultipartUploader starts an upload from an already collected configuration, which Put reuses after validating once
func (c *Client) newMultipartUploader(ctx context.Context, pathname string, config writeConfig) (*MultipartUploader, error) {
	upload, err := c.createMultipartUpload(ctx, pathname, &config)
	if err != nil {
		return nil, err
	}

	return &MultipartUploader{
		client:   c,
		pathname: pathname,
		config:   config,
		upload:   upload,
	}, nil
}

// validateUpload rejects identifiers no part could be attached to
func validateUpload(upload MultipartUpload) error {
	if upload.UploadID == "" {
		return newValidationError("upload", "multipart UploadID is required")
	}
	if upload.Key == "" {
		return newValidationError("upload", "multipart Key is required")
	}

	return nil
}

// validateParts ensures every completed part can be identified by number and ETag
func validateParts(parts []UploadedPart) error {
	if len(parts) == 0 {
		return newValidationError("parts", "at least one multipart part is required")
	}
	for _, part := range parts {
		if part.PartNumber <= 0 || part.ETag == "" {
			return newValidationError("parts", "every multipart part requires a positive PartNumber and an ETag")
		}
	}

	return nil
}
