package oidc_test

import (
	"context"
	"fmt"
	"os"

	"github.com/vercel/vercel-go/oidc"
)

func ExampleGetToken() {
	// Vercel sets the token. The example sets one so that it runs anywhere
	err := os.Setenv("VERCEL_OIDC_TOKEN", "header.e30.signature")
	if err != nil {
		panic(err)
	}

	err = os.Unsetenv("VERCEL_OIDC_TOKEN_FILE")
	if err != nil {
		panic(err)
	}

	token, err := oidc.GetToken(context.Background(), nil)
	if err != nil {
		panic(err)
	}

	fmt.Println("Authorization: Bearer " + token)
	// Output: Authorization: Bearer header.e30.signature
}
