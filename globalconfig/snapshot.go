package globalconfig

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/vercel/vercel-go/functions"
)

const maxSnapshotBytes = 5 * 1024 * 1024

type managedState struct {
	id        string
	teamID    string
	seedDir   string
	seedOnce  sync.Once
	seed      *localSnapshot
	seedFlags bool
	mu        sync.Mutex
	ownerID   string
	owner     managedOwner
}

type managedOwner struct {
	snapshot *localSnapshot
	flight   *managedFlight
	revoked  bool
}

type managedFlight struct {
	done    chan struct{}
	minimum int64
}

func newManagedState(id, teamID, seedDir string) *managedState {
	return &managedState{id: id, teamID: teamID, seedDir: seedDir}
}

func validSnapshotID(id string) bool {
	if !strings.HasPrefix(id, "ecfg_") || len(id) <= 5 || len(id) > 128 {
		return false
	}
	for _, c := range id[5:] {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

func decodeSnapshot(data []byte) *localSnapshot {
	var wire struct {
		Version   json.RawMessage            `json:"version"`
		Digest    string                     `json:"digest"`
		UpdatedAt int64                      `json:"updatedAt"`
		Items     map[string]json.RawMessage `json:"items"`
		Purpose   string                     `json:"purpose"`
	}
	if json.Unmarshal(data, &wire) != nil || wire.Digest == "" || wire.UpdatedAt <= 0 || wire.Items == nil || wire.Purpose != "" {
		return nil
	}
	if wire.Version != nil {
		var version int
		if string(wire.Version) == "null" || json.Unmarshal(wire.Version, &version) != nil || version != 1 {
			return nil
		}
	}
	return &localSnapshot{items: wire.Items, digest: wire.Digest, updatedAt: wire.UpdatedAt}
}

func readSeed(id, seedDir string) (*localSnapshot, bool) {
	type location struct{ root, directory string }
	var locations []location
	if seedDir != "" {
		locations = append(locations, location{seedDir, "global-config"})
	}
	locations = append(locations, location{"/var/task/___vc", "global-config"}, location{"/opt", "edge-config"}, location{"/opt", "global-config"})
	for _, loc := range locations {
		root, err := os.OpenRoot(loc.root)
		if err != nil {
			continue
		}
		info, err := root.Lstat(loc.directory)
		if err != nil || !info.IsDir() {
			_ = root.Close()
			continue
		}
		dir, err := root.OpenRoot(loc.directory)
		_ = root.Close()
		if err != nil {
			continue
		}
		openedDir, err := dir.Stat(".")
		if err != nil || !os.SameFile(info, openedDir) {
			_ = dir.Close()
			continue
		}
		info, err = dir.Lstat(id + ".json")
		if err != nil || !info.Mode().IsRegular() || info.Size() > maxSnapshotBytes {
			_ = dir.Close()
			continue
		}
		file, err := dir.Open(id + ".json")
		_ = dir.Close()
		if err != nil {
			continue
		}
		opened, statErr := file.Stat()
		var data []byte
		if statErr == nil && opened.Mode().IsRegular() && os.SameFile(info, opened) {
			data, err = io.ReadAll(io.LimitReader(file, maxSnapshotBytes+1))
		}
		_ = file.Close()
		if err == nil && len(data) <= maxSnapshotBytes {
			var purpose struct {
				Purpose string `json:"purpose"`
			}
			if json.Unmarshal(data, &purpose) == nil && purpose.Purpose == "flags" {
				return nil, true
			}
			if snapshot := decodeSnapshot(data); snapshot != nil {
				return snapshot, false
			}
		}
	}
	return nil, false
}

func (s *clientState) withSnapshot(ctx context.Context, options *ReadOptions, method string, lookup func(localSnapshot) error) (bool, error) {
	snapshot, ok, err := s.developmentSnapshot(ctx, options)
	if err != nil || ok {
		if ok {
			err = lookup(snapshot)
		}
		return ok, err
	}
	if s.managed == nil || options != nil && options.ConsistentRead {
		return false, nil
	}
	served, err := functions.WithGlobalConfigRead(ctx, s.managed.id, func(target functions.GlobalConfigTarget) (functions.GlobalConfigServed, error) {
		return s.managedRead(ctx, target, method, lookup)
	})
	if errors.Is(err, ErrNotFound) {
		return served, ErrNotFound
	}
	if err != nil {
		return served, fmt.Errorf("globalconfig: snapshot read: %w", err)
	}
	return served, nil
}

func (s *clientState) managedRead(ctx context.Context, target functions.GlobalConfigTarget, method string, lookup func(localSnapshot) error) (functions.GlobalConfigServed, error) {
	m := s.managed
	if m.teamID != "" && m.teamID != target.Owner {
		return functions.GlobalConfigServed{}, nil
	}
	m.seedOnce.Do(func() { m.seed, m.seedFlags = readSeed(m.id, m.seedDir) })
	m.mu.Lock()
	if m.ownerID == "" {
		m.ownerID = target.Owner
		m.owner.snapshot = m.seed
		m.seed = nil
		m.owner.revoked = m.seedFlags
	}
	if m.ownerID != target.Owner {
		m.mu.Unlock()
		return functions.GlobalConfigServed{}, nil
	}
	owner := &m.owner
	outcome := functions.GlobalConfigCacheOutcome{Status: functions.GlobalConfigCacheHit, Action: functions.GlobalConfigCacheNone, ReadMethod: method}
	for attempts := range 2 {
		snapshot := owner.snapshot
		if owner.revoked {
			m.mu.Unlock()
			return functions.GlobalConfigServed{}, nil
		}
		if snapshot != nil && target.MinimumMS <= snapshot.updatedAt {
			m.mu.Unlock()
			return functions.GlobalConfigServed{Digest: snapshot.digest, Outcome: outcome}, lookup(*snapshot)
		}
		flight := owner.flight
		if flight == nil {
			flight = &managedFlight{done: make(chan struct{}), minimum: target.MinimumMS}
			owner.flight = flight
			outcome.Action = functions.GlobalConfigCacheRefreshing
			functions.WaitUntil(ctx, func(taskCtx context.Context) { s.refreshManaged(taskCtx, target.Owner, owner, flight) })
		} else {
			outcome.Action = functions.GlobalConfigCacheFollowing
		}
		if snapshot == nil {
			m.mu.Unlock()
			return functions.GlobalConfigServed{}, nil
		}
		outcome.HasNewVersionHeader = true
		if target.MinimumMS-snapshot.updatedAt < 10000 {
			outcome.Status = functions.GlobalConfigCacheStale
			m.mu.Unlock()
			return functions.GlobalConfigServed{Digest: snapshot.digest, Outcome: outcome}, lookup(*snapshot)
		}
		outcome.IsBlocking = true
		m.mu.Unlock()
		select {
		case <-ctx.Done():
			return functions.GlobalConfigServed{}, fmt.Errorf("globalconfig: snapshot wait: %w", ctx.Err())
		case <-flight.done:
		}
		ctxErr := ctx.Err()
		if ctxErr != nil {
			return functions.GlobalConfigServed{}, fmt.Errorf("globalconfig: snapshot wait: %w", ctxErr)
		}
		m.mu.Lock()
		if owner.revoked {
			m.mu.Unlock()
			return functions.GlobalConfigServed{}, nil
		}
		if owner.snapshot != nil && owner.snapshot.updatedAt >= target.MinimumMS {
			snapshot = owner.snapshot
			outcome.Status = functions.GlobalConfigCacheMiss
			m.mu.Unlock()
			return functions.GlobalConfigServed{Digest: snapshot.digest, Outcome: outcome}, lookup(*snapshot)
		}
		if flight.minimum >= target.MinimumMS || attempts == 1 {
			snapshot = owner.snapshot
			outcome.Status = functions.GlobalConfigCacheStaleIfError
			m.mu.Unlock()
			if snapshot == nil {
				return functions.GlobalConfigServed{}, nil
			}
			return functions.GlobalConfigServed{Digest: snapshot.digest, Outcome: outcome}, lookup(*snapshot)
		}
	}
	m.mu.Unlock()
	return functions.GlobalConfigServed{}, nil
}

func (s *clientState) refreshManaged(parent context.Context, ownerID string, owner *managedOwner, flight *managedFlight) {
	ctx, cancel := context.WithTimeout(parent, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://edge-config.vercel.com/embedded", nil)
	var snapshot *localSnapshot
	var revoked bool
	if err == nil {
		req.Header.Set("X-Edge-Config-Id", s.managed.id)
		req.Header.Set("X-Edge-Config-Token", s.token)
		req.Header.Set("X-Edge-Config-Owner", ownerID)
		req.Header.Set("X-Edge-Config-Min-Updated-At", strconv.FormatInt(flight.minimum, 10))
		var response *http.Response
		response, err = s.httpClient.Do(req)
		if err == nil {
			if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden || response.StatusCode == http.StatusNotFound {
				revoked = true
			} else if response.StatusCode >= 200 && response.StatusCode < 300 {
				var data []byte
				data, err = io.ReadAll(io.LimitReader(response.Body, maxSnapshotBytes+1))
				if err == nil && len(data) <= maxSnapshotBytes {
					var purpose struct {
						Purpose string `json:"purpose"`
					}
					if json.Unmarshal(data, &purpose) == nil && purpose.Purpose == "flags" {
						revoked = true
					} else {
						snapshot = decodeSnapshot(data)
					}
				}
			}
			_ = response.Body.Close()
		} else if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
	}
	m := s.managed
	m.mu.Lock()
	if revoked {
		owner.revoked = true
		owner.snapshot = nil
	} else if snapshot != nil && snapshot.updatedAt >= flight.minimum && (owner.snapshot == nil || snapshot.updatedAt >= owner.snapshot.updatedAt) {
		owner.snapshot = snapshot
	}
	owner.flight = nil
	close(flight.done)
	m.mu.Unlock()
}
