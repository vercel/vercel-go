package functions_test

import (
	"errors"
	"net/http"
	"net/url"
	"testing"

	"github.com/vercel/vercel-go/functions"
)

func TestIPAddress(t *testing.T) {
	for _, address := range []string{"", "127.0.0.1", "2001:db8::1", "not-an-ip"} {
		t.Run(address, func(t *testing.T) {
			headers := make(http.Header)
			headers.Set("X-Real-IP", address)
			headers.Set("X-Forwarded-For", "192.0.2.1")
			if got := functions.IPAddress(headers); got != address {
				t.Fatalf("IPAddress() = %q, want %q", got, address)
			}
		})
	}
	if got := functions.IPAddress(nil); got != "" {
		t.Fatalf("IPAddress(nil) = %q", got)
	}
}

func TestGeolocation(t *testing.T) {
	tests := []struct {
		name    string
		headers map[string]string
		want    functions.Geo
	}{
		{name: "missing headers", want: functions.Geo{Region: "dev1"}},
		{
			name: "proxy headers",
			headers: map[string]string{
				"x-vercel-ip-city":           "Tel Aviv",
				"x-vercel-ip-country":        "IL",
				"x-vercel-ip-country-region": "TA",
				"x-vercel-ip-latitude":       "32.109333",
				"x-vercel-ip-longitude":      "34.855499",
				"x-vercel-ip-postal-code":    "00123",
				"x-vercel-id":                "fra1::request-id",
			},
			want: functions.Geo{
				City: "Tel Aviv", Country: "IL", Flag: "🇮🇱", CountryRegion: "TA",
				Latitude: "32.109333", Longitude: "34.855499", PostalCode: "00123", Region: "fra1",
			},
		},
		{
			name:    "first edge region",
			headers: map[string]string{"x-vercel-id": "hnd1:iad1:sfo1::request-id"},
			want:    functions.Geo{Region: "hnd1"},
		},
		{
			name:    "empty request ID",
			headers: map[string]string{"x-vercel-id": ""},
			want:    functions.Geo{Region: "dev1"},
		},
		{
			name:    "empty first region",
			headers: map[string]string{"x-vercel-id": ":iad1::request-id"},
			want:    functions.Geo{Region: ""},
		},
		{
			name:    "request ID without separator",
			headers: map[string]string{"x-vercel-id": "iad1"},
			want:    functions.Geo{Region: "iad1"},
		},
		{
			name:    "percent encoded city",
			headers: map[string]string{"x-vercel-ip-city": "S%C3%A3o%20Paulo", "x-vercel-ip-country": "BR"},
			want:    functions.Geo{City: "São Paulo", Country: "BR", Flag: "🇧🇷", Region: "dev1"},
		},
		{
			name:    "literal plus",
			headers: map[string]string{"x-vercel-ip-city": "A+B%2BC"},
			want:    functions.Geo{City: "A+B+C", Region: "dev1"},
		},
		{
			name:    "decode once",
			headers: map[string]string{"x-vercel-ip-city": "%2520"},
			want:    functions.Geo{City: "%20", Region: "dev1"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			headers := make(http.Header)
			for key, value := range tt.headers {
				headers.Set(key, value)
			}
			got, err := functions.Geolocation(headers)
			if err != nil || got != tt.want {
				t.Fatalf("Geolocation() = %+v, %v; want %+v, nil", got, err, tt.want)
			}
		})
	}
	got, err := functions.Geolocation(nil)
	if err != nil || got != (functions.Geo{Region: "dev1"}) {
		t.Fatalf("Geolocation(nil) = %+v, %v", got, err)
	}
}

func TestGeolocationCountryFlag(t *testing.T) {
	for _, tt := range []struct{ country, flag string }{
		{"US", "🇺🇸"}, {"JP", "🇯🇵"}, {"", ""}, {"AAA", ""}, {"us", ""}, {"U1", ""}, {"1S", ""}, {"Ü", ""},
	} {
		t.Run(tt.country, func(t *testing.T) {
			headers := make(http.Header)
			headers.Set("X-Vercel-Ip-Country", tt.country)
			geo, err := functions.Geolocation(headers)
			if err != nil || geo.Flag != tt.flag || geo.Country != tt.country {
				t.Fatalf("Geolocation() = %+v, %v; want country %q, flag %q", geo, err, tt.country, tt.flag)
			}
		})
	}
}

func TestGeolocationInvalidCity(t *testing.T) {
	for _, city := range []string{"%", "%GG", "%FF", "%C3%28", "%C0%AF", "%ED%A0%80", "%F4%90%80%80", "\xff"} {
		t.Run(city, func(t *testing.T) {
			headers := make(http.Header)
			headers.Set("X-Vercel-Ip-City", city)
			geo, err := functions.Geolocation(headers)
			if err == nil || geo != (functions.Geo{}) {
				t.Fatalf("Geolocation() = %+v, %v; want zero Geo and error", geo, err)
			}
			if city == "%" {
				var escapeError url.EscapeError
				if !errors.As(err, &escapeError) {
					t.Fatalf("error does not wrap url.EscapeError: %v", err)
				}
			}
		})
	}
}
