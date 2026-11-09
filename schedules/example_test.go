package schedules_test

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/vercel/vercel-go/schedules"
)

//nolint:testableexamples // Running this example requires the Schedules API and a Vercel OIDC token
func ExampleNew() {
	client, err := schedules.New(nil)
	if err != nil {
		log.Print(err)
		return
	}

	// Every day at 03:00 UTC
	schedule, err := client.Create(context.Background(), "cleanup", schedules.Expression{Cron: "0 3 * * *"}, "scheduled-cleanup", nil)
	if err != nil {
		log.Print(err)
		return
	}
	fmt.Println(schedule.State)
}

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
