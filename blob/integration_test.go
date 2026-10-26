//go:build token_test

package blob

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	// publicTokenEnvironment holds a read-write token for a Blob store created with public access
	publicTokenEnvironment = "BLOB_PUBLIC_READ_WRITE_TOKEN" // #nosec G101 -- not a credential
	// privateTokenEnvironment holds a read-write token for a Blob store created with private access
	privateTokenEnvironment = "BLOB_PRIVATE_READ_WRITE_TOKEN" // #nosec G101 -- not a credential

	// prefixEnvironment names the folder this run owns, which the workflow derives from the run it belongs to
	prefixEnvironment = "BLOB_TEST_PREFIX"

	// integrationRoot namespaces every object these tests create so a store can be shared with other data
	integrationRoot = "vercelblob-go-integration/"
	// integrationOperationTimeout bounds one test against a slow or unreachable service
	integrationOperationTimeout = 3 * time.Minute
	// integrationConsistencyTimeout bounds polling for results that are only eventually consistent
	integrationConsistencyTimeout = 45 * time.Second
	// integrationListLimit bounds a full listing so a large store cannot stall the run
	integrationListLimit = 500
	// revalidationAttempts bounds how long a conditional read waits for the object CDN to hold the object
	revalidationAttempts = 10
)

// integrationRunPrefix resolves once so every test in one binary writes to the same folder
var integrationRunPrefix = sync.OnceValues(runPrefix)

// pathnameUnsafe matches the characters a test name may contain that do not belong in an object pathname
var pathnameUnsafe = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

// testStore pairs a read-write token with the access level its Blob store was created for
type testStore struct {
	name   string
	token  string
	access Access
}

// runPrefix resolves the folder that isolates this run from every other run of the same tests
//
// Continuous integration passes a folder derived from the workflow run and its attempt number
// That keeps parallel runs and re-runs from sharing objects, and lets one run be cleaned up by prefix afterwards
func runPrefix() (string, error) {
	configured := strings.TrimSpace(os.Getenv(prefixEnvironment))
	if configured == "" {
		// A local run has no workflow identity of its own, so give it one that is still unique
		generated := integrationRoot + "local-" + runIdentifier() + "/"
		log.Printf("%s is not set, so this run owns %s", prefixEnvironment, generated)

		return generated, nil
	}

	if !strings.HasSuffix(configured, "/") {
		configured += "/"
	}

	// Cleanup deletes everything below this prefix, so it must stay inside the folder these tests own
	switch {
	case !strings.HasPrefix(configured, integrationRoot):
		return "", fmt.Errorf("%s must start with %q", prefixEnvironment, integrationRoot)
	case configured == integrationRoot:
		return "", fmt.Errorf("%s must name a folder below %q", prefixEnvironment, integrationRoot)
	case strings.Contains(configured, "//"):
		return "", fmt.Errorf(`%s cannot contain "//"`, prefixEnvironment)
	}

	//nolint:gosec // G706: the prefix is quoted, so a crafted value cannot forge a log line
	log.Printf("this run owns %q", configured)

	return configured, nil
}

// runIdentifier produces a prefix segment that no concurrent local run can collide with
func runIdentifier() string {
	timestamp := time.Now().UTC().Format("20060102-150405")

	var random [6]byte
	_, err := rand.Read(random[:])
	if err != nil {
		return timestamp + "-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	}

	return timestamp + "-" + hex.EncodeToString(random[:])
}

// configuredStores reads both credentials without failing so the startup sweep can be skipped
func configuredStores() []testStore {
	stores := make([]testStore, 0, 2)

	publicToken := strings.TrimSpace(os.Getenv(publicTokenEnvironment))
	if publicToken != "" {
		stores = append(stores, testStore{name: "public", token: publicToken, access: AccessPublic})
	}

	privateToken := strings.TrimSpace(os.Getenv(privateTokenEnvironment))
	if privateToken != "" {
		stores = append(stores, testStore{name: "private", token: privateToken, access: AccessPrivate})
	}

	return stores
}

// requireStores fails loudly because a missing credential would otherwise hide untested code
func requireStores(t *testing.T) []testStore {
	t.Helper()

	stores := configuredStores()
	require.Len(t, stores, 2, "the token_test build requires %s and %s", publicTokenEnvironment, privateTokenEnvironment)

	return stores
}

// requireStore returns one named store for behavior that differs between store classes
func requireStore(t *testing.T, name string) testStore {
	t.Helper()

	for _, store := range requireStores(t) {
		if store.name == name {
			return store
		}
	}

	t.Fatalf("no %s store is configured", name)
	return testStore{}
}

// newStoreClient builds a client bound to one store credential
func newStoreClient(t *testing.T, store testStore) *Client {
	t.Helper()

	client, err := NewFromToken(store.token, &ClientOptions{
		Access:     store.access,
		HTTPClient: newIntegrationHTTPClient(),
	})
	require.NoError(t, err)
	require.NotEmpty(t, client.StoreID(), "the read-write token must embed a store ID")

	return client
}

// newIntegrationHTTPClient bounds every transfer so a hung connection fails the test instead of the job
func newIntegrationHTTPClient() *http.Client {
	return &http.Client{Timeout: integrationOperationTimeout}
}

// testContext bounds all requests made by one test
func testContext(t *testing.T) context.Context {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), integrationOperationTimeout)
	t.Cleanup(cancel)

	return ctx
}

// testPrefix namespaces every object one test creates inside the folder this run owns
func testPrefix(t *testing.T) string {
	t.Helper()

	prefix, err := integrationRunPrefix()
	require.NoError(t, err)

	return prefix + pathnameUnsafe.ReplaceAllString(t.Name(), "-") + "/"
}

// testPathname derives a unique object pathname from the running test
func testPathname(t *testing.T, name string) string {
	t.Helper()

	return testPrefix(t) + name
}

// putTestObject uploads one object and schedules its removal
//
// Access is a property of the client, so every object a test writes matches the store it was written to
func putTestObject(t *testing.T, ctx context.Context, client *Client, name string, data []byte) PutResult {
	t.Helper()

	result, err := client.Put(ctx, testPathname(t, name), data, nil)
	require.NoError(t, err)
	deleteOnCleanup(t, ctx, client, result.URL)

	return result
}

// deleteOnCleanup removes the objects a test created even when one of its assertions fails
func deleteOnCleanup(t *testing.T, ctx context.Context, client *Client, urls ...string) {
	t.Helper()

	if len(urls) == 0 {
		return
	}

	// Cleanup runs after the test context is canceled, so the deletion must not inherit that cancellation
	detached := context.WithoutCancel(ctx)
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(detached, time.Minute)
		defer cancel()

		err := client.DeleteMany(cleanupCtx, urls, nil)
		if err != nil {
			t.Logf("cleanup of %v failed: %v", urls, err)
		}
	})
}

// requireObjectAbsent waits for a deletion to become visible to the metadata API
func requireObjectAbsent(t *testing.T, ctx context.Context, client *Client, urlOrPathname string) {
	t.Helper()

	eventually(t, "blob "+urlOrPathname+" is removed", func() bool {
		_, err := client.Head(ctx, urlOrPathname, nil)
		return errors.Is(err, ErrNotFound)
	})
}

// requireObjectContent reads an object and compares it with the bytes it was last written with
func requireObjectContent(t *testing.T, ctx context.Context, client *Client, store testStore, urlOrPathname string, expected []byte) {
	t.Helper()

	// The service rejects cache=0 for a public store, so only a private read can ask for origin
	options := &GetOptions{SkipCache: store.access == AccessPrivate}

	// The common case matches on the first read and must not pay for polling
	downloaded, err := client.Get(ctx, urlOrPathname, options)
	require.NoError(t, err)
	if checksum(downloaded.Data) == checksum(expected) {
		return
	}

	// A public read is served by the object CDN, which can hold a replaced object for a moment
	eventually(t, "blob "+urlOrPathname+" serves the content it was last written with", func() bool {
		downloaded, err := client.Get(ctx, urlOrPathname, options)
		if err != nil {
			return false
		}

		return checksum(downloaded.Data) == checksum(expected)
	})
}

// revalidateUntilNotModified reads an object with a validator until the service reports it unmodified, and says whether it ever did
//
// The service answers a matching validator with 304 only while the object CDN is holding the object, which a caller cannot make it do
func revalidateUntilNotModified(t *testing.T, ctx context.Context, client *Client, objectURL string, options *GetOptions) (GetResult, bool) {
	t.Helper()

	for attempt := range revalidationAttempts {
		if attempt > 0 {
			time.Sleep(time.Second)
		}

		downloaded, err := client.Get(ctx, objectURL, options)
		if errors.Is(err, ErrNotModified) {
			require.Empty(t, downloaded.Data, "a revalidated read carries no body")

			return downloaded, true
		}
		require.NoError(t, err)
	}

	t.Logf("the service answered 200 for a matching validator on %s", objectURL)

	return GetResult{}, false
}

// randomData produces incompressible content so size and checksum assertions cannot pass by accident
func randomData(t *testing.T, size int) []byte {
	t.Helper()

	data := make([]byte, size)
	_, err := rand.Read(data)
	require.NoError(t, err)

	return data
}

// checksum identifies object content without printing megabytes into a failure message
func checksum(data []byte) string {
	sum := sha256.Sum256(data)

	return hex.EncodeToString(sum[:])
}

// eventually polls a condition because listings and deletions are only eventually consistent
func eventually(t *testing.T, description string, check func() bool) {
	t.Helper()

	deadline := time.Now().Add(integrationConsistencyTimeout)
	delay := 250 * time.Millisecond
	for {
		satisfied := check()
		if satisfied {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("condition was never satisfied: %s", description)
		}

		time.Sleep(delay)
		delay = min(2*delay, 3*time.Second)
	}
}

// listAll collects every blob under a prefix so assertions never depend on one page of results
func listAll(t *testing.T, ctx context.Context, client *Client, prefix string) []Info {
	t.Helper()

	blobs := make([]Info, 0)
	for blob, err := range client.ListAll(ctx, &ListAllOptions{Prefix: prefix}) {
		require.NoError(t, err)
		require.Less(t, len(blobs), integrationListLimit, "listing of %s did not terminate", prefix)

		blobs = append(blobs, blob)
	}

	return blobs
}

// blobPathnames projects a listing onto the pathnames tests assert against
func blobPathnames(blobs []Info) []string {
	pathnames := make([]string, 0, len(blobs))
	for _, blob := range blobs {
		pathnames = append(pathnames, blob.Pathname)
	}

	return pathnames
}

// mutateETag produces a well-formed ETag that cannot match the stored object
func mutateETag(etag string) string {
	quoted := strings.HasPrefix(etag, `"`) && strings.HasSuffix(etag, `"`) && len(etag) > 1
	value := etag
	if quoted {
		value = etag[1 : len(etag)-1]
	}

	// Replacing the final character keeps the shape the service expects
	if value == "" {
		value = "0"
	} else {
		replacement := "0"
		if strings.HasSuffix(value, "0") {
			replacement = "1"
		}
		value = value[:len(value)-1] + replacement
	}

	if quoted {
		return `"` + value + `"`
	}

	return value
}

// mutateTokenSecret keeps a token addressed at a real store while invalidating its signature
func mutateTokenSecret(token string) string {
	separator := strings.LastIndexByte(token, '_')
	if separator < 0 || separator == len(token)-1 {
		return token + "x"
	}

	return token[:separator+1] + mutateETag(token[separator+1:])
}

// downloadWithoutCredentials reads an object URL the way an anonymous browser would
func downloadWithoutCredentials(t *testing.T, ctx context.Context, objectURL string) (int, []byte, http.Header) {
	t.Helper()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, objectURL, nil)
	require.NoError(t, err)

	res, err := newIntegrationHTTPClient().Do(req)
	require.NoError(t, err)
	//nolint:errcheck // The body is fully consumed before this returns
	defer res.Body.Close()

	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)

	return res.StatusCode, body, res.Header.Clone()
}

// requireBlobError asserts that the service rejected a request instead of failing locally
func requireBlobError(t *testing.T, err error) *APIError {
	t.Helper()

	require.Error(t, err)

	var blobError *APIError
	require.ErrorAs(t, err, &blobError)
	require.GreaterOrEqual(t, blobError.StatusCode, http.StatusBadRequest)

	return blobError
}

// progressRecorder collects upload progress events that the transport emits from its own goroutine
type progressRecorder struct {
	mu     sync.Mutex
	events []UploadProgress
}

// record stores one event under the lock that makes the recorder safe for the transport goroutine
func (r *progressRecorder) record(progress UploadProgress) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.events = append(r.events, progress)
}

// snapshot copies the recorded events so assertions never read the slice being appended to
func (r *progressRecorder) snapshot() []UploadProgress {
	r.mu.Lock()
	defer r.mu.Unlock()

	return slices.Clone(r.events)
}

// requireCompleteProgress asserts the callback contract a caller relies on to render an upload bar
func requireCompleteProgress(t *testing.T, events []UploadProgress, total int64) {
	t.Helper()

	require.NotEmpty(t, events)
	require.Zero(t, events[0].Loaded, "the first event reports that nothing has been uploaded yet")

	// Progress must never move backwards because callers render it directly
	previous := int64(0)
	for _, event := range events {
		require.GreaterOrEqual(t, event.Loaded, previous)
		require.LessOrEqual(t, event.Percentage, float64(100))
		previous = event.Loaded
	}

	final := events[len(events)-1]
	require.Equal(t, total, final.Loaded)
	require.Equal(t, total, final.Total)
	require.InDelta(t, float64(100), final.Percentage, 0.001)
}
