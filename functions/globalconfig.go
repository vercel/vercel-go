package functions

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// GlobalConfigTarget is the platform's per-request target for a Global Config.
// Its owner is syntactically validated but is not proof of a client's binding.
// MinimumMS is the minimum advertised version in Unix milliseconds.
type GlobalConfigTarget struct {
	Owner     string
	MinimumMS int64
}

// GlobalConfigCacheStatus describes which snapshot served a read.
type GlobalConfigCacheStatus string

// GlobalConfig cache statuses use the platform's metric vocabulary.
const (
	GlobalConfigCacheHit          GlobalConfigCacheStatus = "HIT"
	GlobalConfigCacheMiss         GlobalConfigCacheStatus = "MISS"
	GlobalConfigCacheStale        GlobalConfigCacheStatus = "STALE"
	GlobalConfigCacheStaleIfError GlobalConfigCacheStatus = "STALE_IF_ERROR"
)

// GlobalConfigCacheAction describes refresh work associated with a read.
type GlobalConfigCacheAction string

// GlobalConfig cache actions use the platform's metric vocabulary.
const (
	GlobalConfigCacheNone       GlobalConfigCacheAction = "NONE"
	GlobalConfigCacheRefreshing GlobalConfigCacheAction = "REFRESHING"
	GlobalConfigCacheFollowing  GlobalConfigCacheAction = "FOLLOWING"
)

// GlobalConfigCacheOutcome describes how a snapshot served a read.
type GlobalConfigCacheOutcome struct {
	Status              GlobalConfigCacheStatus
	Action              GlobalConfigCacheAction
	ReadMethod          string
	IsBlocking          bool
	HasNewVersionHeader bool
}

// GlobalConfigServed identifies the snapshot used by a read. An empty Digest
// declines the local read and emits no metric.
type GlobalConfigServed struct {
	Digest  string
	Outcome GlobalConfigCacheOutcome
}

type globalConfigMetadata struct {
	owner    string
	versions map[string]int64
}

func validGlobalConfigID(id string) bool {
	return strings.HasPrefix(id, "ecfg_") && len(id) > 5 && len(id) <= 128 && asciiAlphanumeric(id[5:])
}

func asciiAlphanumeric(value string) bool {
	for _, c := range value {
		if !isASCIIAlphanumeric(c) {
			return false
		}
	}
	return value != ""
}

func isASCIIAlphanumeric(c rune) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

func parseGlobalConfigMetadata(headers http.Header) globalConfigMetadata {
	owners := headers.Values("X-Vercel-Owner-Id")
	versions := headers.Values("X-Vercel-Edge-Config-Versions")
	if len(owners) != 1 || len(versions) != 1 || len(owners[0]) > 128 || len(versions[0]) > 8192 {
		return globalConfigMetadata{}
	}
	owner := owners[0]
	for _, c := range owner {
		if !isASCIIAlphanumeric(c) && c != '_' && c != '-' {
			return globalConfigMetadata{}
		}
	}
	if owner == "" {
		return globalConfigMetadata{}
	}
	parsed := make(map[string]int64)
	for part := range strings.SplitSeq(versions[0], ";") {
		id, timestamp, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok || !validGlobalConfigID(id) {
			return globalConfigMetadata{}
		}
		ms, err := strconv.ParseInt(timestamp, 10, 64)
		if err != nil || ms <= 0 {
			return globalConfigMetadata{}
		}
		if _, exists := parsed[id]; exists {
			return globalConfigMetadata{}
		}
		parsed[id] = ms
	}
	return globalConfigMetadata{owner: owner, versions: parsed}
}

type globalConfigMetric struct {
	Type    string                    `json:"type"`
	Payload globalConfigMetricPayload `json:"payload"`
}

type globalConfigMetricPayload struct {
	Context endContext               `json:"context"`
	Type    string                   `json:"type"`
	Payload globalConfigMetricFields `json:"payload"`
}

type globalConfigMetricFields struct {
	ID                  string                  `json:"edgeConfigId"`
	Digest              string                  `json:"edgeConfigDigest"`
	ReadID              string                  `json:"edgeConfigRequestId"`
	Duration            int64                   `json:"duration"`
	Source              string                  `json:"source"`
	CacheStatus         GlobalConfigCacheStatus `json:"cacheStatus"`
	CacheAction         GlobalConfigCacheAction `json:"cacheAction"`
	ReadMethod          string                  `json:"readMethod"`
	IsBlocking          bool                    `json:"isBlocking"`
	HasNewVersionHeader bool                    `json:"hasNewVersionInHeader"`
	IsFirstRead         bool                    `json:"isFirstEdgeConfigRead"`
}

var hasReportedGlobalConfigRead atomic.Bool

// WithGlobalConfigRead runs lookup only while a matching platform request and
// its reporting connection are live. Wrap the outermost HTTP handler in Handler
// and pass its request context. Without that integration, matching valid platform
// metadata, or a usable connection, it returns false without calling lookup.
// Handler captures the owner and version headers once; it cannot authenticate
// headers on its own. Only use this integration where Vercel controls ingress.
// The caller must establish that the native deployment credential and owner
// authorize this config, and must exclude flags-purpose snapshots. This function
// does not validate that binding.
//
// lookup must return a nonempty Digest only if it served the read, including a
// missing item. It must not retain the target or defer the read beyond the call.
// An empty Digest declines, so the caller can use its ordinary HTTP path. A
// nonempty Digest reports one read and returns true, along with lookup's error.
// If reporting fails after lookup, the result is preserved and the connection
// is disabled; the caller must not retry the read. A successful socket write
// does not guarantee ingestion. ctx and lookup must not be nil.
func WithGlobalConfigRead(ctx context.Context, id string, lookup func(GlobalConfigTarget) (GlobalConfigServed, error)) (bool, error) {
	ctxErr := ctx.Err()
	if ctxErr != nil {
		return false, fmt.Errorf("global config read: %w", ctxErr)
	}
	scope, _ := ctx.Value(scopeKey{}).(*requestScope)
	if scope == nil || !scope.ipc.usable() {
		return false, nil
	}
	ms, ok := scope.config.versions[id]
	if !ok || !scope.acquire() {
		return false, nil
	}
	defer scope.release()
	if !scope.ipc.usable() {
		return false, nil
	}
	var random [16]byte
	_, randomErr := rand.Read(random[:])
	if randomErr != nil {
		return false, nil
	}
	ctxErr = ctx.Err()
	if ctxErr != nil {
		return false, fmt.Errorf("global config read: %w", ctxErr)
	}
	random[6] = random[6]&0x0f | 0x40
	random[8] = random[8]&0x3f | 0x80
	uuid := hex.EncodeToString(random[:])
	readID := "ecfg:req:" + uuid[:8] + "-" + uuid[8:12] + "-" + uuid[12:16] + "-" + uuid[16:20] + "-" + uuid[20:]
	started := time.Now()
	served, err := lookup(GlobalConfigTarget{Owner: scope.config.owner, MinimumMS: ms})
	if served.Digest == "" {
		return false, err
	}
	outcome := served.Outcome
	message := globalConfigMetric{
		Type: "metric",
		Payload: globalConfigMetricPayload{
			Context: endContext{InvocationID: scope.invocationID, RequestID: scope.requestID},
			Type:    "edge-config-metric",
			Payload: globalConfigMetricFields{
				ID:                  id,
				Digest:              served.Digest,
				ReadID:              readID,
				Duration:            time.Since(started).Round(time.Millisecond).Milliseconds(),
				Source:              "go",
				CacheStatus:         outcome.Status,
				CacheAction:         outcome.Action,
				ReadMethod:          outcome.ReadMethod,
				IsBlocking:          outcome.IsBlocking,
				HasNewVersionHeader: outcome.HasNewVersionHeader,
				IsFirstRead:         hasReportedGlobalConfigRead.CompareAndSwap(false, true),
			},
		},
	}
	encoded, marshalErr := json.Marshal(message)
	if marshalErr != nil {
		scope.ipc.fail()
	} else {
		// A failed write may still have dispatched the complete metric.
		_ = scope.ipc.write(append(encoded, 0))
	}
	return true, err
}
