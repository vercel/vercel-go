package blob

import (
	"net/http"
	"slices"
	"time"
)

// ClientOptions holds configuration shared by the client constructors
type ClientOptions struct {
	// Access selects the visibility of the store the client addresses, and defaults to AccessPublic
	//
	// A store is created public or private, so the class is fixed for every operation the client performs
	Access Access
	// HTTPClient performs all control-plane and object requests, letting an application own timeouts and instrumentation
	//
	// It defaults to http.DefaultClient
	HTTPClient *http.Client
	// APIURL overrides the Vercel Blob control-plane URL
	APIURL string
}

// NewFromTokenSourceOptions configures NewFromTokenSource
type NewFromTokenSourceOptions struct {
	ClientOptions

	// StoreID selects the store the client addresses
	//
	// It is required when the source returns OIDC tokens, which embed no store, and optional when it returns read-write tokens, which name their own
	StoreID string
}

// PutOptions configures Put and PutStream
type PutOptions struct {
	// ContentType sets the content type stored with the object
	//
	// Vercel infers one from the pathname extension when it is empty
	ContentType string
	// CacheControlMaxAge sets how long the object may be served from cache
	//
	// Zero sends no header, and any other value must be at least one minute, which is the shortest the service accepts
	// The duration is sent in whole seconds, so anything finer is truncated
	CacheControlMaxAge time.Duration
	// AddRandomSuffix controls whether Vercel appends a random suffix to the pathname
	AddRandomSuffix RandomSuffix
	// AllowOverwrite controls whether the write may replace an object that already exists
	AllowOverwrite Overwrite
	// IfMatch requires the target to carry the given ETag
	//
	// It also requires AllowOverwrite set to OverwriteAllow, because a conditional replacement cannot create a new pathname
	IfMatch string
	// OnUploadProgress reports bytes consumed from the upload body
	//
	// The callback runs while the transport sends the body, so a slow one slows the upload
	// Calls never overlap, and the last one reports 100 percent once the service accepts the upload
	//
	// A retry starts the progress over from zero
	OnUploadProgress func(UploadProgress)
	// Multipart uploads the body in bounded parts instead of one request
	//
	// It keeps memory flat for a large or unknown-length stream, and is never sent on the wire
	Multipart bool
}

// CopyOptions configures Copy
//
// It has no AllowOverwrite field, because the service replaces a copy destination whether or not overwriting was requested
type CopyOptions struct {
	// ContentType sets the content type stored with the copy
	ContentType string
	// CacheControlMaxAge sets how long the copy may be served from cache
	//
	// Zero sends no header, and any other value must be at least one minute
	CacheControlMaxAge time.Duration
	// AddRandomSuffix controls whether Vercel appends a random suffix to the destination pathname
	AddRandomSuffix RandomSuffix
	// IfMatch requires the destination to carry the given ETag
	IfMatch string
}

// MultipartOptions configures NewMultipartUploader and ResumeMultipartUploader
type MultipartOptions struct {
	// ContentType sets the content type stored with the object
	ContentType string
	// CacheControlMaxAge sets how long the object may be served from cache
	//
	// Zero sends no header, and any other value must be at least one minute
	CacheControlMaxAge time.Duration
	// AddRandomSuffix controls whether Vercel appends a random suffix to the pathname
	AddRandomSuffix RandomSuffix
	// AllowOverwrite controls whether the upload may replace an object that already exists
	AllowOverwrite Overwrite
	// IfMatch requires the target to carry the given ETag
	//
	// It also requires AllowOverwrite set to OverwriteAllow, because a conditional replacement cannot create a new pathname
	IfMatch string
	// OnUploadProgress reports bytes consumed from each part body
	//
	// Calls for one part never overlap, and the last one reports 100 percent once the service accepts the part
	//
	// A retried part starts its progress over from zero
	OnUploadProgress func(UploadProgress)
}

// PresignOptions configures CreateClientUploadToken and PresignUpload
type PresignOptions struct {
	// ContentType sets the content type the client upload declares
	//
	// It also becomes the only allowed content type when AllowedContentTypes is empty
	ContentType string
	// CacheControlMaxAge sets how long the uploaded object may be served from cache
	//
	// Zero sends no header, and any other value must be at least one minute
	CacheControlMaxAge time.Duration
	// AddRandomSuffix controls whether Vercel appends a random suffix to the pathname
	AddRandomSuffix RandomSuffix
	// AllowOverwrite controls whether the client upload may replace an object that already exists
	AllowOverwrite Overwrite
	// AllowedContentTypes restricts the client upload to the given content types
	AllowedContentTypes []string
	// MaximumSizeInBytes caps the size of the client upload, and zero sets no limit
	MaximumSizeInBytes int64
	// ExpiresIn sets how long the client upload token stays valid, and zero means one hour
	ExpiresIn time.Duration
}

// CreateFolderOptions configures CreateFolder
//
// It has no fields yet, and exists so options can be added without changing the signature
type CreateFolderOptions struct{}

// GetOptions configures Get and GetStream
type GetOptions struct {
	// IfNoneMatch returns ErrNotModified when the object still carries the given ETag
	IfNoneMatch string
	// SkipCache requests the object from origin instead of the object CDN
	SkipCache bool
	// Headers are copied onto the object request last, so they can replace any header the client set
	//
	// A Range header reads part of the object, and the 206 Partial Content response it gets is a success
	Headers http.Header
}

// HeadOptions configures Head
//
// It has no fields yet, and exists so options can be added without changing the signature
type HeadOptions struct{}

// ListOptions configures List
type ListOptions struct {
	// Limit caps how many blobs the page returns, and zero leaves the page size to the service
	Limit int
	// Prefix restricts the listing to pathnames starting with it
	Prefix string
	// Cursor resumes the listing from the cursor of an earlier page
	Cursor string
	// Mode selects whether the listing folds common prefixes into folders, and empty leaves the choice to the service
	Mode ListMode
}

// ListAllOptions configures ListAll
//
// It has no Cursor field, because ListAll follows the cursor itself
type ListAllOptions struct {
	// Limit caps how many blobs each page returns, and zero leaves the page size to the service
	Limit int
	// Prefix restricts the listing to pathnames starting with it
	Prefix string
	// Mode selects whether the listing folds common prefixes into folders, and empty leaves the choice to the service
	Mode ListMode
}

// DeleteOptions configures Delete
type DeleteOptions struct {
	// IfMatch requires the blob to carry the given ETag
	IfMatch string
}

// DeleteManyOptions configures DeleteMany
//
// It has no fields yet, and exists so options can be added without changing the signature
type DeleteManyOptions struct{}

// writeConfig is the policy of every operation that writes an object, collected from whichever options struct the call took
type writeConfig struct {
	// options names the struct the policy came from, so a validation error names the field the caller set
	options             string
	contentType         string
	cacheControlMaxAge  time.Duration
	addRandomSuffix     RandomSuffix
	allowOverwrite      Overwrite
	ifMatch             string
	onUploadProgress    func(UploadProgress)
	multipart           bool
	allowedContentTypes []string
	maximumSizeInBytes  int64
	expiresIn           time.Duration
}

// listConfig is the query of one listing page, collected from either listing options struct
type listConfig struct {
	// options names the struct the query came from, so a validation error names the field the caller set
	options string
	limit   int
	prefix  string
	cursor  string
	mode    ListMode
}

// optionsValue copies the struct an options pointer refers to, where nil stands for every default
func optionsValue[T any](options *T) T {
	if options == nil {
		var zero T
		return zero
	}

	return *options
}

// newPutConfig collects the options of Put and PutStream
func newPutConfig(options *PutOptions) writeConfig {
	value := optionsValue(options)

	return writeConfig{
		options:            "PutOptions",
		contentType:        value.ContentType,
		cacheControlMaxAge: value.CacheControlMaxAge,
		addRandomSuffix:    value.AddRandomSuffix,
		allowOverwrite:     value.AllowOverwrite,
		ifMatch:            value.IfMatch,
		onUploadProgress:   value.OnUploadProgress,
		multipart:          value.Multipart,
	}
}

// newCopyConfig collects the options of Copy
func newCopyConfig(options *CopyOptions) writeConfig {
	value := optionsValue(options)

	return writeConfig{
		options:            "CopyOptions",
		contentType:        value.ContentType,
		cacheControlMaxAge: value.CacheControlMaxAge,
		addRandomSuffix:    value.AddRandomSuffix,
		ifMatch:            value.IfMatch,
	}
}

// newMultipartConfig collects the options of the multipart uploader constructors
//
// The uploader keeps the copy, so a caller changing its struct later does not change an upload in flight
func newMultipartConfig(options *MultipartOptions) writeConfig {
	value := optionsValue(options)

	return writeConfig{
		options:            "MultipartOptions",
		contentType:        value.ContentType,
		cacheControlMaxAge: value.CacheControlMaxAge,
		addRandomSuffix:    value.AddRandomSuffix,
		allowOverwrite:     value.AllowOverwrite,
		ifMatch:            value.IfMatch,
		onUploadProgress:   value.OnUploadProgress,
	}
}

// newPresignConfig collects the options of the presign calls
//
// The allowed content types are cloned, so a caller changing its slice later cannot change a policy already validated
func newPresignConfig(options *PresignOptions) writeConfig {
	value := optionsValue(options)

	return writeConfig{
		options:             "PresignOptions",
		contentType:         value.ContentType,
		cacheControlMaxAge:  value.CacheControlMaxAge,
		addRandomSuffix:     value.AddRandomSuffix,
		allowOverwrite:      value.AllowOverwrite,
		allowedContentTypes: slices.Clone(value.AllowedContentTypes),
		maximumSizeInBytes:  value.MaximumSizeInBytes,
		expiresIn:           value.ExpiresIn,
	}
}

// newListConfig collects the options of List
func newListConfig(options *ListOptions) listConfig {
	value := optionsValue(options)

	return listConfig{
		options: "ListOptions",
		limit:   value.Limit,
		prefix:  value.Prefix,
		cursor:  value.Cursor,
		mode:    value.Mode,
	}
}

// newListAllConfig collects the options of ListAll, which starts without a cursor and follows the ones the pages return
func newListAllConfig(options *ListAllOptions) listConfig {
	value := optionsValue(options)

	return listConfig{
		options: "ListAllOptions",
		limit:   value.Limit,
		prefix:  value.Prefix,
		mode:    value.Mode,
	}
}

// header encodes the decision in the numeric boolean @vercel/blob uses, and reports false for the default, which sends no header
func (o Overwrite) header() (string, bool) {
	if o == OverwriteDefault {
		return "", false
	}

	return boolHeader(o == OverwriteAllow), true
}

// valid reports whether the value is one of the declared constants
func (o Overwrite) valid() bool {
	return o >= OverwriteDefault && o <= OverwriteDeny
}

// header encodes the decision in the numeric boolean @vercel/blob uses, and reports false for the default, which sends no header
func (s RandomSuffix) header() (string, bool) {
	if s == RandomSuffixDefault {
		return "", false
	}

	return boolHeader(s == RandomSuffixEnabled), true
}

// valid reports whether the value is one of the declared constants
func (s RandomSuffix) valid() bool {
	return s >= RandomSuffixDefault && s <= RandomSuffixDisabled
}
