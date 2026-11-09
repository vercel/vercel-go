package schedules_test

import (
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/vercel/vercel-go/schedules"
)

//nolint:testableexamples // Running this example requires the Schedules API and a Vercel OIDC token
func ExampleClient_Create() {
	http.HandleFunc("POST /reports", func(w http.ResponseWriter, r *http.Request) {
		client, err := schedules.NewFromRequest(r, nil)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		// Send a follow-up report to the send-report queue topic in an hour
		_, err = client.Create(r.Context(), "follow-up", schedules.Expression{At: time.Now().Add(time.Hour)}, "send-report", nil)
		if errors.Is(err, schedules.ErrAlreadyExists) {
			w.WriteHeader(http.StatusConflict)
			return
		}
		if err != nil {
			log.Print(err)
			http.Error(w, "schedule the report", http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	})
}
