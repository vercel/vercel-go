// Command handler serves one synthetic Global Config item.
package main

import (
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/vercel/vercel-go/globalconfig"
)

func main() {
	c, err := globalconfig.NewFromEnv(nil)
	if err != nil {
		log.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("GET /{$}", configHandler(c))
	server := &http.Server{Addr: ":8080", Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	log.Fatal(server.ListenAndServe())
}

func configHandler(c *globalconfig.Client) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		result, err := c.Get(r.Context(), "synthetic_probe", nil)
		switch {
		case errors.Is(err, globalconfig.ErrNotFound):
			http.NotFound(w, r)
		case err != nil:
			http.Error(w, "configuration unavailable", http.StatusBadGateway)
		default:
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "private, no-store")
			_, _ = w.Write(result.Data)
		}
	})
}
