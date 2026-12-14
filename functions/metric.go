package functions

import (
	"context"
	"encoding/json"
	"math"
	"strings"
)

const (
	metricFieldLimit     = 64
	metricAttributeLimit = 50
)

// Metric records a numeric custom metric for the active Vercel Function
// invocation. Pass the context from a request wrapped with Handler, or the
// context passed to a WaitUntil task. Use nil for no attributes.
//
// Metric is best-effort: it does nothing without an active invocation on a
// supported runtime or when the metric is invalid. The runtime sanitizes
// unsupported characters and enforces its per-invocation limit.
func Metric(ctx context.Context, name string, value float64, attributes map[string]string) {
	scope, _ := ctx.Value(scopeKey{}).(*requestScope)
	if scope == nil || !scope.ipc.usable() || !validMetric(name, value, attributes) || !scope.acquire() {
		return
	}
	defer scope.release()

	message, err := json.Marshal(customMetricMessage{
		Type: "custom-metric",
		Payload: customMetricPayload{
			Context: endContext{InvocationID: scope.invocationID, RequestID: scope.requestID},
			Metric:  customMetric{Name: name, Value: value, Attributes: attributes},
		},
	})
	if err == nil {
		scope.ipc.send(append(message, 0))
	}
}

func validMetric(name string, value float64, attributes map[string]string) bool {
	if !validMetricField(name) || strings.HasPrefix(name, "vercel.") ||
		math.IsNaN(value) || math.IsInf(value, 0) || len(attributes) > metricAttributeLimit {
		return false
	}
	for key, attr := range attributes {
		if !validMetricField(key) || !validMetricField(attr) {
			return false
		}
	}

	return true
}

func validMetricField(s string) bool { return len(s) > 0 && len(s) < metricFieldLimit }

type customMetricMessage struct {
	Type    string              `json:"type"`
	Payload customMetricPayload `json:"payload"`
}

type customMetricPayload struct {
	Context endContext   `json:"context"`
	Metric  customMetric `json:"metric"`
}

type customMetric struct {
	Name       string            `json:"name"`
	Value      float64           `json:"value"`
	Attributes map[string]string `json:"attributes,omitempty"`
}
