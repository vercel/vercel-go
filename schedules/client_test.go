package schedules_test

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/vercel/vercel-go/schedules"
)

// request is one request the test server received.
type request struct {
	Method        string
	Path          string
	Query         string
	Authorization string
	Client        string
	Body          string
}

// newServer answers every request with status and response, and records what
// it received.
func newServer(t *testing.T, status int, response string) (*httptest.Server, *[]request) {
	t.Helper()

	var received []request
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		received = append(received, request{
			Method:        r.Method,
			Path:          r.URL.EscapedPath(),
			Query:         r.URL.RawQuery,
			Authorization: r.Header.Get("Authorization"),
			Client:        r.Header.Get("X-Vss-Client"),
			Body:          string(body),
		})
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, response)
	}))
	t.Cleanup(server.Close)

	return server, &received
}

func newClient(t *testing.T, server *httptest.Server) *schedules.Client {
	t.Helper()

	client, err := schedules.New(&schedules.ClientOptions{BaseURL: server.URL, Token: "token"})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	return client
}

func errorOf[T any](_ T, err error) error {
	return err
}

// assertJSON compares JSON documents, ignoring key order.
func assertJSON(t *testing.T, got string, want string) {
	t.Helper()

	var gotValue, wantValue any
	err := json.Unmarshal([]byte(got), &gotValue)
	if err != nil {
		t.Fatalf("unmarshal %s: %v", got, err)
	}
	err = json.Unmarshal([]byte(want), &wantValue)
	if err != nil {
		t.Fatalf("unmarshal %s: %v", want, err)
	}
	if !reflect.DeepEqual(gotValue, wantValue) {
		t.Fatalf("body = %s; want %s", got, want)
	}
}

const cronSchedule = `{
	"scheduleId": "sch_1", "ownerId": "team_1", "projectId": "prj_1",
	"name": "cleanup", "namespace": "default",
	"expression": {"type": "cron", "cron": "0 3 * * *"}, "timezone": "UTC", "jitter": 5,
	"target": {"type": "queue", "topic": "scheduled-cleanup"},
	"state": "active", "source": "dynamic",
	"createdAt": 1788318000000, "updatedAt": 1788318060000
}`

func TestCreateSendsACronScheduleAndReadsTheResponse(t *testing.T) {
	server, received := newServer(t, http.StatusCreated, cronSchedule)

	got, err := newClient(t, server).Create(t.Context(), "cleanup", schedules.Expression{Cron: "0 3 * * *"}, "scheduled-cleanup", &schedules.CreateOptions{
		Jitter:  5 * time.Minute,
		Payload: map[string]int{"days": 30},
	})
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}

	req := (*received)[0]
	if req.Method != http.MethodPost || req.Path != "/v1/schedules" {
		t.Fatalf("request = %s %s; want POST /v1/schedules", req.Method, req.Path)
	}
	if req.Authorization != "Bearer token" || req.Client != "sdk" {
		t.Fatalf("Authorization = %q, X-Vss-Client = %q; want the token and sdk", req.Authorization, req.Client)
	}
	assertJSON(t, req.Body, `{
		"name": "cleanup",
		"expression": {"type": "cron", "cron": "0 3 * * *"},
		"jitter": 5,
		"target": {"type": "queue", "topic": "scheduled-cleanup"},
		"payload": {"days": 30}
	}`)

	want := schedules.Schedule{
		ScheduleID: "sch_1",
		OwnerID:    "team_1",
		ProjectID:  "prj_1",
		Name:       "cleanup",
		Namespace:  "default",
		Expression: schedules.Expression{Cron: "0 3 * * *"},
		Timezone:   "UTC",
		Jitter:     5 * time.Minute,
		Target:     schedules.Target{Type: schedules.TargetQueue, Topic: "scheduled-cleanup"},
		State:      schedules.StateActive,
		Source:     schedules.SourceDynamic,
		CreatedAt:  time.UnixMilli(1788318000000).UTC(),
		UpdatedAt:  time.UnixMilli(1788318060000).UTC(),
	}
	if got != want {
		t.Fatalf("Create() = %+v; want %+v", got, want)
	}
}

func TestCreateRendersAOneOffAsWallClockMinutes(t *testing.T) {
	newYork, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	// 18:30:20 UTC, in a fixed zone that names no IANA timezone
	at := time.Date(2026, 9, 2, 18, 30, 20, 0, time.UTC).In(time.FixedZone("somewhere", 2*60*60))

	tests := []struct {
		name     string
		timezone string
		want     string
	}{
		{"in UTC without a timezone", "", `{"type": "single", "at": "2026-09-02T18:31:00"}, "timezone": "UTC"`},
		{"in the given timezone", "America/New_York", `{"type": "single", "at": "2026-09-02T14:31:00"}, "timezone": "America/New_York"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server, received := newServer(t, http.StatusCreated, `{
				"name": "follow-up", "expression": {"type": "single", "at": "2026-09-02T14:31:00"},
				"timezone": "America/New_York", "target": {"type": "queue", "topic": "send-report"}
			}`)

			got, err := newClient(t, server).Create(t.Context(), "follow-up", schedules.Expression{At: at}, "send-report", &schedules.CreateOptions{Timezone: tt.timezone})
			if err != nil {
				t.Fatalf("Create() error = %v", err)
			}

			assertJSON(t, (*received)[0].Body, `{"name": "follow-up", "expression": `+tt.want+`, "target": {"type": "queue", "topic": "send-report"}}`)
			// The response is read back in its own timezone
			wantAt := time.Date(2026, 9, 2, 14, 31, 0, 0, newYork)
			if !got.Expression.At.Equal(wantAt) || got.Expression.At.Location().String() != "America/New_York" {
				t.Fatalf("Expression.At = %v; want %v", got.Expression.At, wantAt)
			}
		})
	}
}

func TestUpdateSendsNullToRemoveJitterAndPayload(t *testing.T) {
	server, received := newServer(t, http.StatusOK, cronSchedule)

	_, err := newClient(t, server).Update(t.Context(), "cleanup", &schedules.UpdateOptions{
		Namespace:     "jobs",
		RemoveJitter:  true,
		RemovePayload: true,
	})
	if err != nil {
		t.Fatalf("Update() error = %v", err)
	}

	req := (*received)[0]
	if req.Method != http.MethodPatch || req.Path != "/v1/schedules/cleanup" || req.Query != "namespace=jobs" {
		t.Fatalf("request = %s %s?%s; want PATCH /v1/schedules/cleanup?namespace=jobs", req.Method, req.Path, req.Query)
	}
	assertJSON(t, req.Body, `{"jitter": null, "payload": null}`)
}

func TestEnableSendsUntilInUnixMilliseconds(t *testing.T) {
	server, received := newServer(t, http.StatusOK, cronSchedule)
	until := time.UnixMilli(1788400000000)

	_, err := newClient(t, server).Enable(t.Context(), "cleanup", &schedules.EnableOptions{Until: until})
	if err != nil {
		t.Fatalf("Enable() error = %v", err)
	}

	req := (*received)[0]
	if req.Method != http.MethodPost || req.Path != "/v1/schedules/cleanup/enable" {
		t.Fatalf("request = %s %s; want POST /v1/schedules/cleanup/enable", req.Method, req.Path)
	}
	assertJSON(t, req.Body, `{"until": 1788400000000}`)
}

func TestListAllFollowsTheCursor(t *testing.T) {
	var queries []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.RawQuery)
		if r.URL.Query().Get("cursor") == "" {
			_, _ = io.WriteString(w, `{"data": [`+cronSchedule+`], "cursor": "next"}`)
			return
		}
		_, _ = io.WriteString(w, `{"data": [`+cronSchedule+`], "cursor": null}`)
	}))
	t.Cleanup(server.Close)

	count := 0
	for _, err := range newClient(t, server).ListAll(t.Context(), &schedules.ListAllOptions{Limit: 1}) {
		if err != nil {
			t.Fatalf("ListAll() error = %v", err)
		}
		count++
	}

	if count != 2 || len(queries) != 2 || queries[0] != "limit=1" || queries[1] != "cursor=next&limit=1" {
		t.Fatalf("ListAll() yielded %d schedules from queries %q; want 2 from [limit=1 cursor=next&limit=1]", count, queries)
	}
}

func TestAPIErrorsMatchTheirSentinels(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		retryAfter string
		body       string
		sentinel   error
		code       string
		message    string
	}{
		{"error envelope", http.StatusConflict, "", `{"error": {"code": "schedule_already_exists", "message": "Schedule exists"}}`, schedules.ErrAlreadyExists, "schedule_already_exists", "Schedule exists"},
		{"retry after", http.StatusTooManyRequests, "30", `{"error": {"code": "rate_limited", "message": "Slow down"}}`, schedules.ErrRateLimited, "rate_limited", "Slow down"},
		{"stripped envelope", http.StatusNotFound, "", `not here`, schedules.ErrNotFound, "not_found", "not here"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tt.retryAfter != "" {
					w.Header().Set("Retry-After", tt.retryAfter)
				}
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			t.Cleanup(server.Close)

			_, err := newClient(t, server).Get(t.Context(), "cleanup", nil)

			var apiErr *schedules.APIError
			if !errors.Is(err, tt.sentinel) || !errors.As(err, &apiErr) {
				t.Fatalf("Get() error = %v; want an *APIError matching %v", err, tt.sentinel)
			}
			if apiErr.StatusCode != tt.status || apiErr.Code != tt.code || apiErr.Message != tt.message {
				t.Fatalf("APIError = %+v; want status %d, code %q, message %q", apiErr, tt.status, tt.code, tt.message)
			}
			if tt.retryAfter != "" && apiErr.RetryAfter != 30*time.Second {
				t.Fatalf("APIError.RetryAfter = %v; want 30s", apiErr.RetryAfter)
			}
		})
	}
}

func TestInvalidInputIsRejectedBeforeARequest(t *testing.T) {
	server, received := newServer(t, http.StatusOK, cronSchedule)
	client := newClient(t, server)

	ctx := t.Context()
	cron := schedules.Expression{Cron: "0 3 * * *"}

	tests := []struct {
		name string
		err  error
	}{
		{"a dot name", errorOf(client.Get(ctx, "..", nil))},
		{"no expression", errorOf(client.Create(ctx, "cleanup", schedules.Expression{}, "topic", nil))},
		{"cron and at", errorOf(client.Create(ctx, "cleanup", schedules.Expression{Cron: cron.Cron, At: time.Now()}, "topic", nil))},
		{"sub-minute jitter", errorOf(client.Create(ctx, "cleanup", cron, "topic", &schedules.CreateOptions{Jitter: 90 * time.Second}))},
		{"jitter and its removal", errorOf(client.Update(ctx, "cleanup", &schedules.UpdateOptions{Jitter: time.Minute, RemoveJitter: true}))},
	}
	for _, tt := range tests {
		if !errors.Is(tt.err, schedules.ErrInvalidInput) {
			t.Errorf("%s: error = %v; want ErrInvalidInput", tt.name, tt.err)
		}
	}
	if len(*received) != 0 {
		t.Fatalf("server received %d requests; want none", len(*received))
	}
}

func TestNewReadsTheTokenFileForEveryRequest(t *testing.T) {
	server, received := newServer(t, http.StatusOK, cronSchedule)
	tokenFile := filepath.Join(t.TempDir(), "token")
	t.Setenv("VERCEL_OIDC_TOKEN_FILE", tokenFile)
	t.Setenv("VERCEL_OIDC_TOKEN", "stale")
	t.Setenv("VERCEL_SCHEDULE_DEV_API_VERSION", "")

	client, err := schedules.New(&schedules.ClientOptions{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	for _, token := range []string{"first", "refreshed"} {
		err = os.WriteFile(tokenFile, []byte(token+"\n"), 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, err = client.Get(t.Context(), "cleanup", nil)
		if err != nil {
			t.Fatalf("Get() error = %v", err)
		}
	}

	if (*received)[0].Authorization != "Bearer first" || (*received)[1].Authorization != "Bearer refreshed" {
		t.Fatalf("Authorization = %q, %q; want the file's token at each request", (*received)[0].Authorization, (*received)[1].Authorization)
	}
}

func TestTheLocalAPISendsTheDevToken(t *testing.T) {
	server, received := newServer(t, http.StatusOK, cronSchedule)
	t.Setenv("VERCEL_SCHEDULE_BASE_URL", server.URL+"/")
	t.Setenv("VERCEL_SCHEDULE_DEV_API_VERSION", "1")
	t.Setenv("VERCEL_SCHEDULE_TOKEN", "dev-token")
	t.Setenv("VERCEL_DEPLOYMENT_ID", "")
	t.Setenv("VERCEL_OIDC_TOKEN", "oidc-token")

	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
	r.Header.Set("X-Vercel-Oidc-Token", "request-token")
	fromRequest, err := schedules.NewFromRequest(r, nil)
	if err != nil {
		t.Fatalf("NewFromRequest() error = %v", err)
	}
	fromEnv, err := schedules.New(nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	for _, client := range []*schedules.Client{fromRequest, fromEnv} {
		_, err = client.Get(t.Context(), "cleanup", nil)
		if err != nil {
			t.Fatalf("Get() error = %v", err)
		}
	}

	for _, req := range *received {
		if req.Authorization != "Bearer dev-token" {
			t.Fatalf("Authorization = %q; want the local API token", req.Authorization)
		}
	}
}

func TestNewFromRequestUsesTheRequestToken(t *testing.T) {
	server, received := newServer(t, http.StatusOK, cronSchedule)
	t.Setenv("VERCEL_OIDC_TOKEN", "environment-token")
	t.Setenv("VERCEL_SCHEDULE_DEV_API_VERSION", "")

	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
	r.Header.Set("X-Vercel-Oidc-Token", "request-token")
	client, err := schedules.NewFromRequest(r, &schedules.ClientOptions{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("NewFromRequest() error = %v", err)
	}
	_, err = client.Get(t.Context(), "cleanup", nil)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}

	if (*received)[0].Authorization != "Bearer request-token" {
		t.Fatalf("Authorization = %q; want the request's token", (*received)[0].Authorization)
	}
}

func TestNewFailsWithoutATokenInTheEnvironment(t *testing.T) {
	// A Vercel Function gets its token with each request, not in the environment.
	t.Setenv("VERCEL_OIDC_TOKEN_FILE", "")
	t.Setenv("VERCEL_OIDC_TOKEN", "")
	t.Setenv("VERCEL_SCHEDULE_DEV_API_VERSION", "")

	_, err := schedules.New(nil)
	if err == nil || !strings.Contains(err.Error(), "NewFromRequest") {
		t.Fatalf("New() error = %v; want it to name NewFromRequest", err)
	}
}

func TestClientOptionsTokenReplacesTheRequestToken(t *testing.T) {
	server, received := newServer(t, http.StatusOK, cronSchedule)
	t.Setenv("VERCEL_OIDC_TOKEN", "environment-token")

	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
	r.Header.Set("X-Vercel-Oidc-Token", "request-token")
	client, err := schedules.NewFromRequest(r, &schedules.ClientOptions{BaseURL: server.URL, Token: "explicit-token"})
	if err != nil {
		t.Fatalf("NewFromRequest() error = %v", err)
	}
	_, err = client.Get(t.Context(), "cleanup", nil)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}

	if (*received)[0].Authorization != "Bearer explicit-token" {
		t.Fatalf("Authorization = %q; want ClientOptions.Token", (*received)[0].Authorization)
	}
}
