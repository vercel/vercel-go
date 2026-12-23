package globalconfig_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"

	"github.com/vercel/vercel-go/globalconfig"
)

func ExampleNewFromConnectionString() {
	client, err := globalconfig.NewFromConnectionString("edge-config:id=ecfg_example&token=synthetic-token", nil)
	if err != nil {
		panic(err)
	}
	fmt.Println(client != nil)
	// Output: true
}

func ExampleClient_Get() {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"message":"Hello"}`))
	}))
	defer server.Close()
	client, err := globalconfig.NewFromConnectionString(server.URL+"/ecfg_example?token=synthetic-token", &globalconfig.ClientOptions{DisableDevelopmentCache: true})
	if err != nil {
		panic(err)
	}
	result, err := client.Get(context.Background(), "banner", nil)
	if errors.Is(err, globalconfig.ErrNotFound) {
		fmt.Println("No banner configured")
		return
	}
	if err != nil {
		panic(err)
	}
	var banner *struct {
		Message string `json:"message"`
	}
	{
		err := json.Unmarshal(result.Data, &banner)
		if err != nil {
			panic(err)
		}
	}
	if banner == nil {
		fmt.Println("Banner is null")
		return
	}
	fmt.Println(banner.Message)
	// Output: Hello
}
