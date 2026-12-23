package globalconfig_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/vercel/vercel-go/globalconfig"
)

type oracleRequest struct {
	Method  string            `json:"method"`
	Path    string            `json:"path"`
	Query   string            `json:"query"`
	Headers map[string]string `json:"headers"`
}

type oracleCase struct {
	Name             string   `json:"name"`
	Operation        string   `json:"operation"`
	Key              string   `json:"key"`
	Keys             []string `json:"keys"`
	Consistent       bool     `json:"consistent"`
	RootPath         bool     `json:"rootPath"`
	ImplicitRootPath bool     `json:"implicitRootPath"`
	Response         struct {
		Status  int               `json:"status"`
		Headers map[string]string `json:"headers"`
		Body    string            `json:"body"`
	} `json:"response"`
	Requests []oracleRequest `json:"requests"`
	Output   struct {
		Kind  string          `json:"kind"`
		Value json.RawMessage `json:"value"`
	} `json:"output"`
}

func TestOracle(t *testing.T) {
	t.Setenv("NODE_ENV", "production")
	t.Setenv("VERCEL_ENV", "")

	data, err := os.ReadFile("testdata/oracle.json")
	if err != nil {
		t.Fatal(err)
	}
	var corpus struct {
		Revision string       `json:"revision"`
		Cases    []oracleCase `json:"cases"`
	}
	{
		err := json.Unmarshal(data, &corpus)
		if err != nil {
			t.Fatal(err)
		}
	}
	if corpus.Revision != "8b782e8051680dd933a73f35a5eae438e86f98e7" {
		t.Fatal("unexpected oracle revision")
	}
	for _, tc := range corpus.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			var mu sync.Mutex
			var requests []oracleRequest
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				headers := make(map[string]string)
				for _, name := range []string{"authorization", "cache-control", "x-edge-config-sdk", "x-edge-config-vercel-env", "x-edge-config-min-updated-at", "if-none-match"} {
					value := r.Header.Get(name)
					if value == "" {
						continue
					}
					switch name {
					case "authorization":
						if value == "Bearer synthetic-token" {
							value = "Bearer <token>"
						} else {
							value = "<unexpected>"
						}
					case "x-edge-config-sdk":
						if strings.Contains(value, "github.com/vercel/vercel-go/globalconfig") {
							value = "<sdk>"
						} else {
							value = "<unexpected>"
						}
					}
					headers[name] = value
				}
				mu.Lock()
				requests = append(requests, oracleRequest{Method: r.Method, Path: r.URL.EscapedPath(), Query: r.URL.RawQuery, Headers: headers})
				mu.Unlock()
				for name, value := range tc.Response.Headers {
					w.Header().Set(name, value)
				}
				w.WriteHeader(tc.Response.Status)
				_, _ = w.Write([]byte(tc.Response.Body))
			}))
			defer server.Close()
			connection := server.URL + "/ecfg_example?token=synthetic-token"
			if tc.RootPath {
				connection = server.URL + "/?id=ecfg_example&token=synthetic-token"
			} else if tc.ImplicitRootPath {
				connection = server.URL + "?id=ecfg_example&token=synthetic-token"
			}
			client, err := globalconfig.NewFromConnectionString(connection, nil)
			if err != nil {
				t.Fatalf("construct client: %v", err)
			}
			options := &globalconfig.ReadOptions{ConsistentRead: tc.Consistent}
			var value json.RawMessage
			switch tc.Operation {
			case "get":
				var result globalconfig.GetResult
				result, err = client.Get(context.Background(), tc.Key, options)
				value = result.Data
			case "has":
				var result globalconfig.HasResult
				result, err = client.Has(context.Background(), tc.Key, options)
				value, _ = json.Marshal(result.Exists)
			case "getAll":
				var result globalconfig.GetAllResult
				result, err = client.GetAll(context.Background(), tc.Keys, options)
				value, _ = json.Marshal(result.Items)
			case "digest":
				var result globalconfig.DigestResult
				result, err = client.Digest(context.Background(), options)
				value, _ = json.Marshal(result.Digest)
			default:
				t.Fatalf("unknown oracle operation %q", tc.Operation)
			}
			switch tc.Output.Kind {
			case "value":
				if err != nil {
					t.Errorf("read returned error: %v", err)
				} else {
					var got, want any
					if json.Unmarshal(value, &got) != nil || json.Unmarshal(tc.Output.Value, &want) != nil || !reflect.DeepEqual(got, want) {
						t.Errorf("read JSON = %s, want %s", value, tc.Output.Value)
					}
				}
			case "missing":
				if !errors.Is(err, globalconfig.ErrNotFound) {
					t.Errorf("Get error = %v, want ErrNotFound", err)
				}
			case "store-missing", "unauthorized":
				var apiErr *globalconfig.APIError
				if errors.Is(err, globalconfig.ErrNotFound) || !errors.As(err, &apiErr) || apiErr.StatusCode != tc.Response.Status {
					t.Errorf("Get error = %v, want APIError status %d", err, tc.Response.Status)
				}
			default:
				t.Fatalf("unknown oracle output %q", tc.Output.Kind)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(requests) == 0 {
				requests = []oracleRequest{}
			}
			if !reflect.DeepEqual(requests, tc.Requests) {
				t.Errorf("requests = %#v, want %#v", requests, tc.Requests)
			}
		})
	}
}
