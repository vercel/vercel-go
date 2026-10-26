package blob

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const defaultPresignExpiry = time.Hour

// clientTokenPrefix opens every signed client upload token, which is spelled vercel_blob_client_<store>_<payload>
const clientTokenPrefix = "vercel_blob_client_" // #nosec G101 -- a token prefix, not a credential

type clientTokenPayload struct {
	Pathname            string   `json:"pathname"`
	AllowedContentTypes []string `json:"allowedContentTypes,omitempty"`
	MaximumSizeInBytes  int64    `json:"maximumSizeInBytes,omitempty"`
	ValidUntil          int64    `json:"validUntil"`
	AllowOverwrite      bool     `json:"allowOverwrite"`
	AddRandomSuffix     bool     `json:"addRandomSuffix"`
	CacheControlMaxAge  int      `json:"cacheControlMaxAge"`
}

// CreateClientUploadToken signs a short-lived token scoped to one upload pathname
//
// Signing needs a Vercel Blob read-write token, which an OIDC credential is not
func (c *Client) CreateClientUploadToken(ctx context.Context, pathname string, options *PresignOptions) (ClientUploadToken, error) {
	return c.createClientUploadToken(ctx, pathname, newPresignConfig(options))
}

// createClientUploadToken signs a token from an already collected configuration, which PresignUpload reuses
func (c *Client) createClientUploadToken(ctx context.Context, pathname string, config writeConfig) (ClientUploadToken, error) {
	// Validate the policy before resolving or using the read-write secret
	err := validatePresign(pathname, &config)
	if err != nil {
		return ClientUploadToken{}, err
	}

	// A client signs with the credential it authenticates with, which is the only one whose store is known to be the store it addresses
	token, err := c.token(ctx)
	if err != nil {
		return ClientUploadToken{}, err
	}

	// Both rejections name the credential the client was created with, because replacing it is the fix
	storeID := readWriteTokenStore(token)
	if storeID == "" {
		return ClientUploadToken{}, newValidationError(c.credential, "client upload tokens require a Vercel Blob read-write token, which an OIDC credential is not")
	}

	// NewFromEnv checks a token from the environment up front, so a credential a source returns is only knowable here, where it is about to sign
	if c.storeID != "" && storeID != c.storeID {
		return ClientUploadToken{}, newValidationError(c.credential, "the read-write token addresses store "+storeID+" while the client addresses store "+c.storeID)
	}

	expiresIn := config.expiresIn
	if expiresIn == 0 {
		expiresIn = defaultPresignExpiry
	}
	expiresAt := time.Now().Add(expiresIn)

	// A single allowed content type is implied by the content type the upload will declare
	allowedContentTypes := config.allowedContentTypes
	if len(allowedContentTypes) == 0 && config.contentType != "" {
		allowedContentTypes = []string{config.contentType}
	}

	payloadJSON, err := json.Marshal(clientTokenPayload{
		Pathname:            pathname,
		AllowedContentTypes: allowedContentTypes,
		MaximumSizeInBytes:  config.maximumSizeInBytes,
		ValidUntil:          expiresAt.UnixMilli(),
		AllowOverwrite:      config.allowOverwrite == OverwriteAllow,
		AddRandomSuffix:     config.addRandomSuffix == RandomSuffixEnabled,
		CacheControlMaxAge:  cacheControlSeconds(config.cacheControlMaxAge),
	})
	if err != nil {
		return ClientUploadToken{}, fmt.Errorf("encode client upload token: %w", err)
	}

	// Vercel signs the base64 payload text and wraps signature.payload in base64 once more
	payloadEncoded := base64.StdEncoding.EncodeToString(payloadJSON)
	mac := hmac.New(sha256.New, []byte(token))
	_, _ = mac.Write([]byte(payloadEncoded))
	signature := hex.EncodeToString(mac.Sum(nil))
	secured := base64.StdEncoding.EncodeToString([]byte(signature + "." + payloadEncoded))

	return ClientUploadToken{
		Token:     clientTokenPrefix + storeID + "_" + secured,
		ExpiresAt: expiresAt,
	}, nil
}

// PresignUpload returns the URL and headers needed for a direct client upload
func (c *Client) PresignUpload(ctx context.Context, pathname string, options *PresignOptions) (PresignedUpload, error) {
	// Sign the policy first so no usable request is returned with an invalid scope
	config := newPresignConfig(options)
	uploadToken, err := c.createClientUploadToken(ctx, pathname, config)
	if err != nil {
		return PresignedUpload{}, err
	}

	parsed, err := url.Parse(c.apiURL)
	if err != nil {
		return PresignedUpload{}, fmt.Errorf("parse API URL: %w", err)
	}
	query := parsed.Query()
	query.Set("pathname", pathname)
	parsed.RawQuery = query.Encode()

	// The headers mirror the signed policy, and a field left at its zero value sends none
	headers := make(http.Header)
	headers.Set("Authorization", "Bearer "+uploadToken.Token)
	headers.Set("X-Api-Version", apiVersion)
	c.setWriteHeaders(headers, &config)

	return PresignedUpload{
		URL:       parsed.String(),
		Method:    http.MethodPut,
		Headers:   headers,
		ExpiresAt: uploadToken.ExpiresAt,
	}, nil
}

// validatePresign keeps the signed payload within the client token format accepted by Vercel
func validatePresign(pathname string, config *writeConfig) error {
	err := validateWrite(pathname, config, false)
	if err != nil {
		return err
	}

	if config.maximumSizeInBytes < 0 {
		return newValidationError(config.options+".MaximumSizeInBytes", "MaximumSizeInBytes cannot be negative")
	}
	if config.expiresIn < 0 {
		return newValidationError(config.options+".ExpiresIn", "ExpiresIn cannot be negative")
	}
	for _, contentType := range config.allowedContentTypes {
		if strings.TrimSpace(contentType) == "" {
			return newValidationError(config.options+".AllowedContentTypes", "allowed content types cannot be empty")
		}
	}

	return nil
}
