package oidc_test

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vercel/vercel-go/oidc"
)

func jwt(expiresAt time.Time) string {
	payload := fmt.Sprintf(`{"exp":%d}`, expiresAt.Unix())

	return "header." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".signature"
}

func writeTokenFile(t *testing.T, content string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "token")

	err := os.WriteFile(path, []byte(content), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	return path
}

func TestGetTokenReadsTheFileOnEveryCall(t *testing.T) {
	first := jwt(time.Now().Add(time.Hour))
	path := writeTokenFile(t, first+"\n")
	t.Setenv("VERCEL_OIDC_TOKEN_FILE", path)
	t.Setenv("VERCEL_OIDC_TOKEN", "stale")

	got, err := oidc.GetToken(context.Background(), nil)
	if err != nil || got != first {
		t.Fatalf("GetToken() = %q, %v; want %q", got, err, first)
	}

	// The platform replaces the token in place
	second := jwt(time.Now().Add(2 * time.Hour))

	err = os.WriteFile(path, []byte(second), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	got, err = oidc.GetToken(context.Background(), &oidc.GetTokenOptions{})
	if err != nil || got != second {
		t.Fatalf("GetToken() after rotation = %q, %v; want %q", got, err, second)
	}
}

func TestGetTokenFallsBackToTheEnvironmentToken(t *testing.T) {
	want := jwt(time.Now().Add(time.Hour))
	t.Setenv("VERCEL_OIDC_TOKEN_FILE", "")
	t.Setenv("VERCEL_OIDC_TOKEN", want)

	got, err := oidc.GetToken(context.Background(), nil)
	if err != nil || got != want {
		t.Fatalf("GetToken() = %q, %v; want %q", got, err, want)
	}
}

func TestGetTokenWithoutAToken(t *testing.T) {
	t.Setenv("VERCEL_OIDC_TOKEN_FILE", "")
	t.Setenv("VERCEL_OIDC_TOKEN", "")

	_, err := oidc.GetToken(context.Background(), nil)
	if !errors.Is(err, oidc.ErrNoToken) {
		t.Fatalf("GetToken() error = %v; want ErrNoToken", err)
	}
}

// A function has no file until the platform writes its first token, and the environment token must not stand in for it
func TestGetTokenDoesNotFallBackWhenTheFileIsMissing(t *testing.T) {
	t.Setenv("VERCEL_OIDC_TOKEN_FILE", filepath.Join(t.TempDir(), "missing"))
	t.Setenv("VERCEL_OIDC_TOKEN", jwt(time.Now().Add(time.Hour)))

	_, err := oidc.GetToken(context.Background(), nil)
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("GetToken() error = %v; want fs.ErrNotExist", err)
	}
}

func TestGetTokenRejectsUnusableTokens(t *testing.T) {
	tests := map[string]struct {
		content string
		want    string
	}{
		"empty file": {content: "\n", want: "empty file"},
		"expired":    {content: jwt(time.Now().Add(-time.Minute)), want: "expired at"},
		"not a JWT":  {content: "token", want: "malformed"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("VERCEL_OIDC_TOKEN_FILE", writeTokenFile(t, test.content))

			got, err := oidc.GetToken(context.Background(), nil)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("GetToken() = %q, %v; want an error containing %q", got, err, test.want)
			}
		})
	}
}
