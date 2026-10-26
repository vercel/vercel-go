package functions_test

import (
	"context"
	"fmt"
	"net/http"

	"github.com/vercel/vercel-go/functions"
)

func ExampleEnvFrom() {
	env := functions.EnvFrom(map[string]string{
		"VERCEL_ENV":    "preview",
		"VERCEL_REGION": "iad1",
	})
	fmt.Println(env.DeploymentEnv, env.Region)
	// Output: preview iad1
}

func ExampleGeolocation() {
	headers := make(http.Header)
	headers.Set("X-Vercel-Ip-City", "S%C3%A3o%20Paulo")
	headers.Set("X-Vercel-Ip-Country", "BR")
	headers.Set("X-Vercel-Id", "gru1:iad1::request-id")

	geo, err := functions.Geolocation(headers)
	if err != nil {
		panic(err)
	}
	fmt.Println(geo.City, geo.Country, geo.Region)
	// Output: São Paulo BR gru1
}

func ExampleWithHeaders() {
	headers := make(http.Header)
	headers.Set("X-Real-IP", "192.0.2.1")
	ctx := functions.WithHeaders(context.Background(), headers)

	fmt.Println(functions.IPAddress(functions.Headers(ctx)))
	// Output: 192.0.2.1
}
