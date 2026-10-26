package blob

import (
	"context"
	"io"
	"net/http"
	"time"
)

// Access identifies the visibility of a Blob store
type Access string

const (
	// AccessPublic addresses a public Blob store
	AccessPublic Access = "public"
	// AccessPrivate addresses a private Blob store
	AccessPrivate Access = "private"
)

// ListMode controls whether List returns a flat result or folds common prefixes into folders
type ListMode string

const (
	// ListModeExpanded returns every matching blob
	ListModeExpanded ListMode = "expanded"
	// ListModeFolded returns blobs and common prefix folders
	ListModeFolded ListMode = "folded"
)

// Overwrite controls whether a write may replace an object that already exists
//
// The zero value sends no header, so the service applies its own default
type Overwrite int

const (
	// OverwriteDefault sends no header, so the service applies its own default
	OverwriteDefault Overwrite = iota
	// OverwriteAllow lets a write replace an existing object
	OverwriteAllow
	// OverwriteDeny rejects a write to a pathname that already exists
	OverwriteDeny
)

// RandomSuffix controls whether Vercel appends a random suffix to the pathname
//
// The zero value sends no header, so the service applies its own default
type RandomSuffix int

const (
	// RandomSuffixDefault sends no header, so the service applies its own default
	RandomSuffixDefault RandomSuffix = iota
	// RandomSuffixEnabled appends a random suffix to the pathname
	RandomSuffixEnabled
	// RandomSuffixDisabled stores the object at the exact pathname
	RandomSuffixDisabled
)

// TokenSource resolves the bearer token for one operation
//
// A source can return short-lived OIDC credentials because the client invokes it for every request
type TokenSource func(ctx context.Context) (string, error)

// UploadProgress reports bytes consumed from an upload body
type UploadProgress struct {
	Loaded     int64
	Total      int64
	Percentage float64
}

// Blob contains the shared fields identifying a Vercel Blob object
//
// Operation results embed it and add the metadata available from that operation
type Blob struct {
	URL         string `json:"url"`
	DownloadURL string `json:"downloadUrl"`
	Pathname    string `json:"pathname"`
	ETag        string `json:"etag"`
}

// Info is the service's record of a stored blob, as Head and List report it
type Info struct {
	Blob

	// Size is the stored object size reported by the service, in bytes
	Size       int64     `json:"size"`
	UploadedAt time.Time `json:"uploadedAt"`
}

// DownloadMetadata describes a download response from the headers the object server sent
//
// Missing headers get the same values as @vercel/blob's get, and a 304 reports no size or content type
type DownloadMetadata struct {
	Blob

	// Size is the Content-Length header, or zero when it is missing or invalid
	//
	// It describes the download rather than the stored object, which Head reports, so a ranged download reports the length of the range
	Size int64 `json:"size"`
	// ContentType is the Content-Type header, or application/octet-stream when it is missing
	ContentType        string `json:"contentType"`
	ContentDisposition string `json:"contentDisposition"`
	// CacheControl is the Cache-Control header the object server sent
	CacheControl string `json:"cacheControl"`
	// UploadedAt is the Last-Modified header, or the time of the download when it is missing or invalid
	UploadedAt time.Time `json:"uploadedAt"`

	// Headers is the response header as Go's HTTP client returned it, for values this package does not model
	//
	// A transport that transparently decompresses a response removes its Content-Encoding and Content-Length
	Headers http.Header `json:"headers"`
}

// GetResult describes a downloaded blob with its content buffered in memory
type GetResult struct {
	DownloadMetadata

	// Data is the blob content, which is nil when the error is ErrNotModified
	Data []byte `json:"-"`
}

// GetStreamResult describes a downloaded blob whose content is still being read from the response
type GetStreamResult struct {
	DownloadMetadata

	// Body streams the blob content, and the caller closes it unless the error is ErrNotModified, which leaves it nil
	Body io.ReadCloser `json:"-"`
}

// HeadResult describes a blob looked up through the control-plane API
type HeadResult struct {
	Info

	ContentType        string `json:"contentType"`
	ContentDisposition string `json:"contentDisposition"`
	// CacheControl is the stored cache policy, which may differ from a download's response headers
	CacheControl string `json:"cacheControl"`
}

// PutResult describes a blob written by Put or PutStream
type PutResult struct {
	Blob

	ContentType        string `json:"contentType"`
	ContentDisposition string `json:"contentDisposition"`
}

// CopyResult describes the blob Copy created
type CopyResult struct {
	Blob

	ContentType        string `json:"contentType"`
	ContentDisposition string `json:"contentDisposition"`
}

// Folder describes a folder marker
type Folder struct {
	URL      string `json:"url"`
	Pathname string `json:"pathname"`
}

// CreateFolderResult describes the folder marker CreateFolder created
type CreateFolderResult struct {
	Folder
}

// ListResult contains one page of blobs
type ListResult struct {
	Blobs   []Info   `json:"blobs"`
	Folders []string `json:"folders,omitempty"`
	Cursor  string   `json:"cursor"`
	HasMore bool     `json:"hasMore"`
}

// MultipartUpload identifies an upload being assembled from parts
//
// ResumeMultipartUploader takes one back, so an application can persist it and continue an upload in another process
type MultipartUpload struct {
	Key      string `json:"key"`
	UploadID string `json:"uploadId"`
}

// UploadedPart identifies one accepted multipart upload part
type UploadedPart struct {
	PartNumber int    `json:"partNumber"`
	ETag       string `json:"etag"`
}

// UploadPartResult describes a part UploadPart or UploadPartStream sent
//
// Complete takes the embedded UploadedPart of every part
type UploadPartResult struct {
	UploadedPart
}

// CompleteResult describes the blob a multipart upload committed
type CompleteResult struct {
	Blob

	ContentType        string `json:"contentType"`
	ContentDisposition string `json:"contentDisposition"`
}

// ClientUploadToken is a signed token scoped to one upload pathname
type ClientUploadToken struct {
	Token     string
	ExpiresAt time.Time
}

// PresignedUpload contains the URL and headers a client uses to upload directly to Vercel Blob
type PresignedUpload struct {
	URL       string
	Method    string
	Headers   http.Header
	ExpiresAt time.Time
}
