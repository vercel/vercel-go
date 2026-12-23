package globalconfig_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/vercel/vercel-go/globalconfig"
)

func TestConstruction(t *testing.T) {
	valid := []string{
		"edge-config:id=ecfg_example&token=synthetic-token",
		"https://global-config.vercel.com/ecfg_example?token=synthetic-token",
		"https://edge-config.vercel.com/ecfg_example/ignored?token=synthetic-token",
		"https://example.test/?id=ecfg_example&token=synthetic-token",
		"https://example.test/ecfg_example?token=synthetic-token",
		"http://127.0.0.1:8000/prefix?id=ecfg_example&token=synthetic-token&version=2",
	}
	for i, connection := range valid {
		t.Run(fmt.Sprintf("valid-%d", i), func(t *testing.T) {
			{
				_, err := globalconfig.NewFromConnectionString(connection, nil)
				if err != nil {
					t.Errorf("valid connection rejected: %v", err)
				}
			}
		})
	}
	invalid := []string{
		"", "global-config:id=ecfg_example&token=synthetic-token", "edge-config:id=ecfg_example",
		"https://example.test/ecfg_example?token=", "https://example.test/?token=synthetic-token",
		"ftp://example.test/ecfg_example?token=synthetic-token", "http://example.test/ecfg_example?token=synthetic-token",
		"https://user:pass@example.test/ecfg_example?token=synthetic-token", "https://example.test/ecfg_example?token=synthetic-token#fragment",
		"https://example.test/ecfg_example?token=synthetic-token&token=other", "https://example.test/ecfg_example?token=bad%0D%0Avalue",
		"https://:443/?id=ecfg_example&token=synthetic-token", "https://example.test/foo/../bar?id=ecfg_example&token=synthetic-token",
		"https://example.test/foo%2fbar?id=ecfg_example&token=synthetic-token", "https://global-config.vercel.com:444/ecfg_example?token=synthetic-token",
	}
	for i, connection := range invalid {
		t.Run(fmt.Sprintf("invalid-%d", i), func(t *testing.T) {
			_, err := globalconfig.NewFromConnectionString(connection, nil)
			var validation *globalconfig.ValidationError
			if !errors.As(err, &validation) {
				t.Fatalf("expected validation error, got %v", err)
			}
			if strings.Contains(err.Error(), "synthetic-token") || strings.Contains(err.Error(), connection) && connection != "" {
				t.Fatal("validation error exposes connection")
			}
		})
	}
}

func TestEnvironmentPrecedence(t *testing.T) {
	t.Setenv("EDGE_CONFIG", "edge-config:id=ecfg_example&token=synthetic-token")
	t.Setenv("GLOBAL_CONFIG", "")
	{
		_, err := globalconfig.NewFromEnv(nil)
		if err == nil {
			t.Fatal("empty primary should not fall back")
		}
	}
	err := os.Unsetenv("GLOBAL_CONFIG")
	if err != nil {
		t.Fatal(err)
	}
	{
		_, err := globalconfig.NewFromEnv(nil)
		if err != nil {
			t.Fatalf("legacy fallback: %v", err)
		}
	}
	t.Setenv("GLOBAL_CONFIG", "invalid")
	{
		_, err := globalconfig.NewFromEnv(nil)
		if err == nil {
			t.Fatal("invalid primary should not fall back")
		}
	}
	{
		_, err := globalconfig.NewFromConnectionString("edge-config:id=ecfg_example&token=synthetic-token", nil)
		if err != nil {
			t.Fatalf("explicit constructor read environment: %v", err)
		}
	}
}

func TestClientReadsChangedValue(t *testing.T) {
	var count atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer synthetic-token" {
			t.Error("unexpected authorization")
		}
		if count.Add(1) == 1 {
			_, _ = w.Write([]byte(`"first"`))
		} else {
			_, _ = w.Write([]byte(`"second"`))
		}
	}))
	defer server.Close()
	client, err := globalconfig.NewFromConnectionString(server.URL+"/ecfg_example?token=synthetic-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"first"`, `"second"`} {
		result, err := client.Get(context.Background(), "feature", nil)
		if err != nil || string(result.Data) != want {
			t.Fatalf("Get = %s, %v; want %s", result.Data, err, want)
		}
	}
}

func TestRedirectNotFollowedAndOptionsNotMutated(t *testing.T) {
	var redirected atomic.Bool
	destination := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirected.Store(true) }))
	defer destination.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, destination.URL, http.StatusFound)
	}))
	defer server.Close()
	originalRedirect := func(*http.Request, []*http.Request) error { return nil }
	hc := &http.Client{CheckRedirect: originalRedirect}
	opts := &globalconfig.ClientOptions{HTTPClient: hc}
	client, err := globalconfig.NewFromConnectionString(server.URL+"/ecfg_example?token=synthetic-token", opts)
	if err != nil {
		t.Fatal(err)
	}
	hc.CheckRedirect = nil
	opts.HTTPClient = nil
	_, err = client.Get(context.Background(), "feature", nil)
	var apiErr *globalconfig.APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusFound || redirected.Load() {
		t.Fatalf("redirect followed or wrong error: %v", err)
	}
	if hc.Timeout != 0 {
		t.Fatal("caller HTTP client mutated")
	}
}

func TestCanceledReadAndZeroClient(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	client, err := globalconfig.NewFromConnectionString("http://127.0.0.1:1/ecfg_example?token=synthetic-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Get(ctx, "feature", nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	var zero globalconfig.Client
	{
		_, err := zero.Get(context.Background(), "feature", nil)
		if err == nil {
			t.Fatal("zero client must fail safely")
		}
	}
}

func TestClientFormattingRedactsCredentials(t *testing.T) {
	const token = "synthetic-token"
	client, err := globalconfig.NewFromConnectionString("edge-config:id=ecfg_example&token="+token, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []any{client, *client} {
		for _, format := range []string{"%v", "%+v", "%#v"} {
			if strings.Contains(fmt.Sprintf(format, value), token) {
				t.Errorf("client formatting leaked credentials with %s", format)
			}
		}
	}
}
