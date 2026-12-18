package oidc_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"

	"github.com/vercel/vercel-go/oidc"
)

func ExampleGetTokenFromEnv() {
	// Vercel sets the token. The example sets one so that it runs anywhere
	err := os.Setenv("VERCEL_OIDC_TOKEN", "header.e30.signature")
	if err != nil {
		panic(err)
	}

	err = os.Unsetenv("VERCEL_OIDC_TOKEN_FILE")
	if err != nil {
		panic(err)
	}

	token, err := oidc.GetTokenFromEnv(context.Background(), nil)
	if err != nil {
		panic(err)
	}

	fmt.Println("Authorization: Bearer " + token)
	// Output: Authorization: Bearer header.e30.signature
}

func ExampleGetTokenFromRequest() {
	handler := func(w http.ResponseWriter, r *http.Request) {
		token, err := oidc.GetTokenFromRequest(r, nil)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)

			return
		}

		fmt.Println("Authorization: Bearer " + token)
	}

	// Vercel sets the header. The example sets one so that it runs anywhere
	r := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", nil)
	r.Header.Set("X-Vercel-Oidc-Token", "header.e30.signature")

	handler(httptest.NewRecorder(), r)
	// Output: Authorization: Bearer header.e30.signature
}
