package queue

import (
	"bytes"
	"errors"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"sync/atomic"
	"testing"
	"time"
)

const fixtureTimestamp = "2026-12-23T00:00:00Z"
const fixtureExpires = "2026-12-24T00:00:00Z"

func writeDelivery(t *testing.T, w http.ResponseWriter, id, receipt string) {
	t.Helper()
	writeDeliveryCount(t, w, id, receipt, "2")
}

func writeDeliveryCount(t *testing.T, w http.ResponseWriter, id, receipt, count string) {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	headers := textproto.MIMEHeader{
		"Vqs-Message-Id": {id}, "Vqs-Receipt-Handle": {receipt}, "Vqs-Timestamp": {fixtureTimestamp},
		"Vqs-Expires-At": {fixtureExpires}, "Content-Type": {jsonContent},
	}
	if count != "" {
		headers.Set("Vqs-Delivery-Count", count)
	}
	part, err := writer.CreatePart(headers)
	if err != nil {
		t.Error(err)
		return
	}
	_, err = part.Write([]byte(`{"id":"` + id + `"}`))
	if err != nil {
		t.Error(err)
		return
	}
	err = writer.Close()
	if err != nil {
		t.Error(err)
		return
	}
	w.Header().Set("Content-Type", mime.FormatMediaType(multipartMixed, map[string]string{"boundary": writer.Boundary()}))
	writeTestBody(t, w, body.String())
}

func TestReceiveAndSettle(t *testing.T) {
	clearQueueEnv(t)
	const route = "/api/v3/topic/orders-created/consumer/billing"
	var receives atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want(t, r.Header.Get("Vqs-Deployment-Id"), "dpl_001")
		switch r.URL.EscapedPath() {
		case route:
			want(t, r.Method, http.MethodPost)
			want(t, r.Header.Get("Accept"), multipartMixed)
			want(t, r.Header.Get("Vqs-Routing"), "pin")
			want(t, r.Header.Get("Vqs-Routing-Source"), "explicit")
			if receives.Add(1) == 1 {
				want(t, r.Header.Get("Vqs-Max-Messages"), "3")
				want(t, r.Header.Get("Vqs-Cursor-Fallback"), "latest")
				want(t, r.Header.Get("Vqs-Visibility-Timeout-Seconds"), "31")
				writeDelivery(t, w, "msg", "lease/handle")
			} else {
				w.WriteHeader(http.StatusNoContent)
			}
		case route + "/id/msg":
			want(t, r.Method, http.MethodPost)
			want(t, r.Header.Get("Vqs-Max-Messages"), "")
			writeDelivery(t, w, "msg", "lease/handle")
		case route + "/lease/lease%2Fhandle":
			want(t, r.Header.Get("Vqs-Routing"), "")
			switch r.Method {
			case http.MethodDelete:
				want(t, requestBody(t, r), "")
			case http.MethodPatch:
				want(t, r.Header.Get("Content-Type"), jsonContent)
				want(t, requestBody(t, r), `{"visibilityTimeoutSeconds":0}`)
			default:
				t.Error("unexpected method", r.Method)
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Error("unexpected route", r.URL.EscapedPath())
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	c, err := NewFromToken("token", &ClientOptions{BaseURL: server.URL, Region: "iad1", DeploymentID: "dpl_001", Routing: RoutingPin})
	must(t, err)
	deliveries, err := c.Receive(t.Context(), "orders-created", "billing", &ReceiveOptions{BatchSize: 3, CursorFallback: CursorLatest, VisibilityTimeout: 30500 * time.Millisecond})
	must(t, err)
	if len(deliveries) != 1 {
		t.Fatalf("want 1 delivery, got %d", len(deliveries))
	}
	d := deliveries[0]
	want(t, d.ID, "msg")
	want(t, d.Region, "iad1")
	want(t, d.Topic, "orders-created")
	want(t, d.ConsumerGroup, "billing")
	want(t, d.CreatedAt.Format(time.RFC3339), fixtureTimestamp)
	want(t, d.ExpiresAt.Format(time.RFC3339), fixtureExpires)
	want(t, d.DeliveryCount, 2)
	want(t, d.ContentType, jsonContent)
	var data map[string]string
	must(t, d.Unmarshal(&data))
	want(t, data["id"], "msg")
	// Editing the message cannot redirect settlement to another lease.
	d.Topic = "not-the-delivery-topic"
	must(t, d.ChangeVisibility(t.Context(), 0))
	must(t, d.Ack(t.Context()))
	must(t, d.Close())
	result, err := c.Receive(t.Context(), "orders-created", "billing", nil)
	must(t, err)
	if result != nil {
		t.Fatalf("want nil, got %v", result)
	}
	byID, err := c.ReceiveByID(t.Context(), "orders-created", "billing", "msg", nil)
	must(t, err)
	want(t, byID.ID, "msg")
}

func TestCorruptedDelivery(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "multipart/mixed; boundary=broken")
		writeTestBody(t, w, "not a multipart body")
	}))
	defer server.Close()
	c := tokenClient(t, server.URL)
	_, err := c.Receive(t.Context(), "orders", "billing", nil)
	if !errors.Is(err, ErrMessageCorrupted) {
		t.Fatalf("want corrupted delivery, got %v", err)
	}
}
