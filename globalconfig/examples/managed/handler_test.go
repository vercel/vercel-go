package managed

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"

	"github.com/vercel/vercel-go/functions"
	"github.com/vercel/vercel-go/globalconfig"
)

func Example() {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`"hello"`))
	}))
	defer upstream.Close()
	previous, existed := os.LookupEnv("GLOBAL_CONFIG")
	defer func() {
		if existed {
			_ = os.Setenv("GLOBAL_CONFIG", previous)
		} else {
			_ = os.Unsetenv("GLOBAL_CONFIG")
		}
	}()
	_ = os.Setenv("GLOBAL_CONFIG", upstream.URL+"/ecfg_example?token=synthetic-token")

	client, err := globalconfig.NewFromEnv(&globalconfig.ClientOptions{DisableDevelopmentCache: true})
	if err != nil {
		panic(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		result, err := client.Get(r.Context(), "greeting", nil)
		if err != nil {
			http.Error(w, "configuration unavailable", http.StatusBadGateway)
			return
		}
		_, _ = w.Write(result.Data)
	})
	// Install this outermost, before middleware that reads Global Config.
	handler := functions.Handler(mux)

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", nil))
	fmt.Println(response.Code, response.Body.String())
	// Output: 200 "hello"
}
