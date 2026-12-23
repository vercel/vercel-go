package functions

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestGlobalConfigReadReportsBeforeRequestEnds(t *testing.T) {
	platform := startFakePlatform(t)
	seen := make(chan GlobalConfigTarget, 1)
	handler := newHandler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		served, err := WithGlobalConfigRead(r.Context(), "ecfg_123", func(target GlobalConfigTarget) (GlobalConfigServed, error) {
			seen <- target
			return GlobalConfigServed{Digest: "digest", Outcome: GlobalConfigCacheOutcome{Status: GlobalConfigCacheHit, Action: GlobalConfigCacheNone, ReadMethod: "get"}}, nil
		})
		if err != nil || !served {
			t.Errorf("WithGlobalConfigRead = %v, %v", served, err)
		}
	}), platform.client(t))
	r := platformRequest(t.Context(), "/", "inv_1", 42)
	r.Header.Set("X-Vercel-Owner-Id", "team_123")
	r.Header.Set("X-Vercel-Edge-Config-Versions", "ecfg_123=12345")
	serve(handler, r)
	if got := receive(t, seen); got.Owner != "team_123" || got.MinimumMS != 12345 {
		t.Fatalf("target = %+v", got)
	}
	var metric struct {
		Type    string `json:"type"`
		Payload struct {
			Context endContext `json:"context"`
			Type    string     `json:"type"`
			Payload struct {
				ID       string `json:"edgeConfigId"`
				Digest   string `json:"edgeConfigDigest"`
				ReadID   string `json:"edgeConfigRequestId"`
				Source   string `json:"source"`
				Duration int64  `json:"duration"`
				Status   string `json:"cacheStatus"`
			} `json:"payload"`
		} `json:"payload"`
	}
	raw := platform.nextRaw(t)
	err := json.Unmarshal(raw[:len(raw)-1], &metric)
	if err != nil {
		t.Fatal(err)
	}
	if metric.Type != "metric" || metric.Payload.Type != "edge-config-metric" || metric.Payload.Context.InvocationID != "inv_1" || metric.Payload.Context.RequestID != 42 || metric.Payload.Payload.ID != "ecfg_123" || metric.Payload.Payload.Digest != "digest" || metric.Payload.Payload.ReadID == "" || metric.Payload.Payload.Source != "go" || metric.Payload.Payload.Status != "HIT" || metric.Payload.Payload.Duration < 0 {
		t.Fatalf("metric = %+v", metric)
	}
	if end := platform.next(t); end.Type != "end" || end.invocationID() != "inv_1" || end.requestID() != 42 {
		t.Fatalf("end = %+v", end)
	}
}
