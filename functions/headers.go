package functions

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"
)

// Geo describes the client location reported by Vercel's proxy. Missing values
// are empty strings, except Region, which defaults to "dev1" without a request ID.
// Coordinates remain strings so a missing value is distinct from zero.
type Geo struct {
	City          string
	Country       string
	Flag          string
	Region        string // First edge region in x-vercel-id, not the execution region.
	CountryRegion string // Region component of the client's ISO 3166-2 code.
	Latitude      string
	Longitude     string
	PostalCode    string
}

// IPAddress returns x-real-ip, or an empty string when absent. It does not
// validate the address or fall back to X-Forwarded-For or the socket address.
func IPAddress(headers http.Header) string {
	return headers.Get("X-Real-IP")
}

// Geolocation reads Vercel's geolocation headers. It percent-decodes the city
// without converting plus signs to spaces. An invalid escape or invalid UTF-8
// city returns a zero Geo and an error. A nil header map is valid.
func Geolocation(headers http.Header) (Geo, error) {
	city, err := url.PathUnescape(headers.Get("X-Vercel-Ip-City"))
	if err != nil {
		return Geo{}, fmt.Errorf("decode city: %w", err)
	}
	if !utf8.ValidString(city) {
		return Geo{}, errors.New("city is not valid UTF-8")
	}

	region := "dev1"
	if requestID := headers.Get("X-Vercel-Id"); requestID != "" {
		region, _, _ = strings.Cut(requestID, ":")
	}

	country := headers.Get("X-Vercel-Ip-Country")
	return Geo{
		City:          city,
		Country:       country,
		Flag:          countryFlag(country),
		Region:        region,
		CountryRegion: headers.Get("X-Vercel-Ip-Country-Region"),
		Latitude:      headers.Get("X-Vercel-Ip-Latitude"),
		Longitude:     headers.Get("X-Vercel-Ip-Longitude"),
		PostalCode:    headers.Get("X-Vercel-Ip-Postal-Code"),
	}, nil
}

func countryFlag(country string) string {
	if len(country) != 2 || country[0] < 'A' || country[0] > 'Z' || country[1] < 'A' || country[1] > 'Z' {
		return ""
	}

	const regionalIndicatorA = '\U0001F1E6'
	return string([]rune{
		regionalIndicatorA + rune(country[0]-'A'),
		regionalIndicatorA + rune(country[1]-'A'),
	})
}
