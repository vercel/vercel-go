package oidc

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testTokenEndpointPath = "/" + "v1/projects/prj_123/token"

type localEnv struct {
	root       string
	projectDir string
	homeDir    string
	dataDir    string
	cliDir     string
	binDir     string
}

func makeJWT(expiresAt time.Time) string {
	return makeJWTWithPayload(fmt.Sprintf(`{"exp":%d}`, expiresAt.Unix()))
}

func makeJWTWithPayload(payload string) string {
	return "header." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".signature"
}

func setupLocalEnv(t *testing.T, projectJSON string) localEnv {
	t.Helper()

	root := t.TempDir()
	projectDir := filepath.Join(root, "project")
	require.NoError(t, os.MkdirAll(filepath.Join(projectDir, ".vercel"), 0o700))

	if projectJSON != "" {
		require.NoError(t, os.WriteFile(filepath.Join(projectDir, ".vercel", "project.json"), []byte(projectJSON), 0o600))
	}

	homeDir := filepath.Join(root, "home")
	dataDir := filepath.Join(homeDir, "data")
	cliDir := filepath.Join(dataDir, "com.vercel.cli")
	require.NoError(t, os.MkdirAll(cliDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(cliDir, "auth.json"), []byte(`{"token":"legacy-login"}`), 0o600))

	binDir := filepath.Join(root, "bin")
	require.NoError(t, os.MkdirAll(binDir, 0o700))

	t.Chdir(projectDir)
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	t.Setenv("XDG_DATA_HOME", dataDir)
	t.Setenv("LOCALAPPDATA", dataDir)
	t.Setenv("APPDATA", dataDir)
	t.Setenv("XDG_DATA_DIRS", "")
	t.Setenv("PATH", binDir)
	t.Setenv("VERCEL_OIDC_TOKEN", "")
	t.Setenv("VERCEL_OIDC_TOKEN_FILE", "")
	t.Setenv("__VERCEL_FF_DPOP", "")
	t.Setenv("VERCEL_TOKEN_STORAGE", "")
	require.NoError(t, os.Unsetenv("VERCEL_TOKEN_STORAGE"))
	require.NoError(t, os.Unsetenv("__VERCEL_FF_DPOP"))

	return localEnv{
		root:       root,
		projectDir: projectDir,
		homeDir:    homeDir,
		dataDir:    dataDir,
		cliDir:     cliDir,
		binDir:     binDir,
	}
}

func setupLegacyServer(t *testing.T, wantQuery, responseToken string) *atomic.Int32 {
	t.Helper()

	var calls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, testTokenEndpointPath, r.URL.Path)
		assert.Equal(t, wantQuery, r.URL.RawQuery)
		assert.Equal(t, "Bearer legacy-login", r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"token":%q}`, responseToken)
	}))
	t.Cleanup(srv.Close)

	origBase := apiBaseURL
	origClient := apiHTTPClient
	apiBaseURL = srv.URL + "/" + "v1"
	apiHTTPClient = srv.Client()

	t.Cleanup(func() {
		apiBaseURL = origBase
		apiHTTPClient = origClient
	})

	return &calls
}

func installFakeCLI(t *testing.T, path, stdout, stderr string, exitCode int) string {
	t.Helper()

	if runtime.GOOS == "windows" {
		t.Skip("fake POSIX shell CLI helper is unix-only")
	}

	argsLog := filepath.Join(filepath.Dir(path), "cli-args.log")
	script := fmt.Sprintf(
		"#!/bin/sh\nfor arg in \"$@\"; do printf '%%s\\n' \"$arg\" >> %s; done\nprintf '%%s' %s\nprintf '%%s' %s >&2\nexit %d\n",
		shellQuote(argsLog),
		shellQuote(stdout),
		shellQuote(stderr),
		exitCode,
	)

	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(script), 0o700)) // #nosec G306 -- test executable

	return argsLog
}

func readArgsLog(t *testing.T, path string) []string {
	t.Helper()

	// #nosec G304 -- path is created inside t.TempDir() by installFakeCLI
	raw, err := os.ReadFile(path)
	require.NoError(t, err)

	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

func TestGetTokenPrefersCLIAndReusesCachedToken(t *testing.T) {
	env := setupLocalEnv(t, `{"projectId":"prj_123","orgId":"team_123"}`)
	fresh := makeJWT(time.Now().Add(time.Hour))
	legacyCalls := setupLegacyServer(t, "source=vercel-oidc-refresh&teamId=team_123", fresh)

	argsLog := installFakeCLI(t, filepath.Join(env.binDir, "vercel"), fmt.Sprintf(`{"token":%q}`+"\n", fresh), "", 0)

	got, err := GetToken(context.Background(), nil)
	require.NoError(t, err)
	assert.Equal(t, fresh, got)
	assert.Equal(t, int32(0), legacyCalls.Load())

	cacheDir := filepath.Join(env.dataDir, "com.vercel.token")
	cacheFile := filepath.Join(cacheDir, "prj_123.json")

	dirInfo, err := os.Stat(cacheDir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), dirInfo.Mode().Perm())

	fileInfo, err := os.Stat(cacheFile)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), fileInfo.Mode().Perm())

	got, err = GetToken(context.Background(), nil)
	require.NoError(t, err)
	assert.Equal(t, fresh, got)

	assert.Equal(t, []string{"project", "token", "prj_123", "--format=json", "--scope", "team_123"}, readArgsLog(t, argsLog))
	assert.Equal(t, int32(0), legacyCalls.Load())
}

func TestGetTokenRefreshesWhenCachedTokenWithin15MinBuffer(t *testing.T) {
	env := setupLocalEnv(t, `{"projectId":"prj_123"}`)
	expiringSoon := makeJWT(time.Now().Add(10 * time.Minute))
	fresh := makeJWT(time.Now().Add(2 * time.Hour))

	require.NoError(t, saveCachedToken("prj_123", expiringSoon))
	argsLog := installFakeCLI(t, filepath.Join(env.binDir, "vercel"), fmt.Sprintf(`{"token":%q}`, fresh), "", 0)

	got, err := GetToken(context.Background(), nil)
	require.NoError(t, err)
	assert.Equal(t, fresh, got)

	assert.Equal(t, []string{"project", "token", "prj_123", "--format=json"}, readArgsLog(t, argsLog))
}

func TestGetTokenRefreshesExpiredEnvTokenInLinkedProject(t *testing.T) {
	env := setupLocalEnv(t, `{"projectId":"prj_123","orgId":"team_123"}`)
	expired := makeJWT(time.Now().Add(-time.Minute))
	fresh := makeJWT(time.Now().Add(time.Hour))

	t.Setenv("VERCEL_OIDC_TOKEN", expired)
	installFakeCLI(t, filepath.Join(env.binDir, "vercel"), fmt.Sprintf(`{"token":%q}`, fresh), "", 0)

	got, err := GetToken(context.Background(), nil)
	require.NoError(t, err)
	assert.Equal(t, fresh, got)
}

func TestGetTokenWalksUpAncestorsForProjectJSON(t *testing.T) {
	env := setupLocalEnv(t, `{"projectId":"prj_123","orgId":"team_123"}`)
	nested := filepath.Join(env.projectDir, "cmd", "server")
	require.NoError(t, os.MkdirAll(nested, 0o700))
	t.Chdir(nested)

	fresh := makeJWT(time.Now().Add(time.Hour))
	installFakeCLI(t, filepath.Join(env.binDir, "vercel"), fmt.Sprintf(`{"token":%q}`, fresh), "", 0)

	got, err := GetToken(context.Background(), nil)
	require.NoError(t, err)
	assert.Equal(t, fresh, got)
}

func TestGetTokenAmbientFileErrorsDoNotFallbackToLocalRefresh(t *testing.T) {
	env := setupLocalEnv(t, `{"projectId":"prj_123"}`)
	fresh := makeJWT(time.Now().Add(time.Hour))
	argsLog := installFakeCLI(t, filepath.Join(env.binDir, "vercel"), fmt.Sprintf(`{"token":%q}`, fresh), "", 0)

	t.Setenv("VERCEL_OIDC_TOKEN_FILE", filepath.Join(env.root, "missing"))
	_, err := GetToken(context.Background(), nil)
	require.ErrorIs(t, err, os.ErrNotExist)

	expiredFile := filepath.Join(env.root, "expired")
	require.NoError(t, os.WriteFile(expiredFile, []byte(makeJWT(time.Now().Add(-time.Minute))), 0o600))
	t.Setenv("VERCEL_OIDC_TOKEN_FILE", expiredFile)
	_, err = GetToken(context.Background(), nil)
	require.ErrorContains(t, err, "expired at")

	_, statErr := os.Stat(argsLog)
	assert.True(t, os.IsNotExist(statErr), "CLI should not have been invoked when VERCEL_OIDC_TOKEN_FILE is set")
}

func TestGetTokenFallsBackToLegacyHTTP(t *testing.T) {
	tests := []struct {
		name      string
		install   bool
		status    int
		stderr    string
		badInterp bool
		noTeam    bool
	}{
		{name: "missing CLI", install: false},
		{name: "missing CLI without teamId", install: false, noTeam: true},
		{name: "nonzero exit without stderr", install: true, status: 23, stderr: ""},
		{name: "nonzero exit with diagnostic", install: true, status: 1, stderr: "Error: Project not found."},
		{name: "older CLI unsupported option", install: true, status: 2, stderr: "Error: unknown option: --format"},
		{name: "missing interpreter ENOENT", install: true, badInterp: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			projectJSON := `{"projectId":"prj_123","orgId":"team_123"}`
			wantQuery := "source=vercel-oidc-refresh&teamId=team_123"
			if tc.noTeam {
				projectJSON = `{"projectId":"prj_123"}`
				wantQuery = "source=vercel-oidc-refresh"
			}

			env := setupLocalEnv(t, projectJSON)
			fresh := makeJWT(time.Now().Add(time.Hour))
			legacyCalls := setupLegacyServer(t, wantQuery, fresh)

			if tc.install {
				cliPath := filepath.Join(env.binDir, "vercel")
				if tc.badInterp {
					if runtime.GOOS == "windows" {
						t.Skip("POSIX shebang test is unix-only")
					}

					require.NoError(t, os.WriteFile(cliPath, []byte("#!"+"/nonexistent/vercel-test-interpreter\n"), 0o700)) // #nosec G306
				} else {
					installFakeCLI(t, cliPath, "", tc.stderr, tc.status)
				}
			}

			got, err := GetToken(context.Background(), nil)
			require.NoError(t, err)
			assert.Equal(t, fresh, got)
			assert.Equal(t, int32(1), legacyCalls.Load())
		})
	}
}

func TestGetTokenNeverUsesLegacyBearerForCLIManagedCredentials(t *testing.T) {
	cases := []struct {
		name     string
		config   string
		dpopFlag *string
		storage  *string
		noAuth   bool
	}{
		{name: "saved dpop", config: `{"dpopLogin":true}`},
		{name: "forced dpop", config: `{"dpopLogin":false}`, dpopFlag: ptr("1")},
		{name: "saved keyring", config: `{"credStorage":"keyring"}`, dpopFlag: ptr("0")},
		{name: "forced keyring", config: `{"credStorage":"file"}`, dpopFlag: ptr("0"), storage: ptr("keyring")},
		{name: "auto storage without auth file", config: `{"credStorage":"auto"}`, noAuth: true},
	}

	for _, hasCLI := range []bool{false, true} {
		for _, tc := range cases {
			mode := "missing-cli"
			if hasCLI {
				mode = "nonzero-exit"
			}

			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				env := setupLocalEnv(t, `{"projectId":"prj_123","orgId":"team_123"}`)
				require.NoError(t, os.WriteFile(filepath.Join(env.cliDir, "config.json"), []byte(tc.config), 0o600))

				if tc.noAuth {
					require.NoError(t, os.Remove(filepath.Join(env.cliDir, "auth.json")))
				}

				if tc.dpopFlag != nil {
					t.Setenv("__VERCEL_FF_DPOP", *tc.dpopFlag)
				}

				if tc.storage != nil {
					t.Setenv("VERCEL_TOKEN_STORAGE", *tc.storage)
				}

				fresh := makeJWT(time.Now().Add(time.Hour))
				legacyCalls := setupLegacyServer(t, "source=vercel-oidc-refresh&teamId=team_123", fresh)

				wantErr := "vercel CLI not found"
				if hasCLI {
					wantErr = "CLI login failed"
					installFakeCLI(t, filepath.Join(env.binDir, "vercel"), "", wantErr, 7)
				}

				_, err := GetToken(context.Background(), nil)
				require.ErrorContains(t, err, wantErr)
				assert.Equal(t, int32(0), legacyCalls.Load())
			})
		}
	}
}

func TestGetTokenKeepsCLIErrorWhenAuthTokenMissing(t *testing.T) {
	env := setupLocalEnv(t, `{"projectId":"prj_123","orgId":"team_123"}`)
	require.NoError(t, os.Remove(filepath.Join(env.cliDir, "auth.json")))
	legacyCalls := setupLegacyServer(t, "source=vercel-oidc-refresh&teamId=team_123", makeJWT(time.Now().Add(time.Hour)))
	installFakeCLI(t, filepath.Join(env.binDir, "vercel"), "", "Project not found", 7)

	_, err := GetToken(context.Background(), nil)
	require.ErrorContains(t, err, "exit code 7")
	require.ErrorContains(t, err, "Project not found")
	assert.Equal(t, int32(0), legacyCalls.Load())
}

func TestGetTokenFallsBackWhenSavedDpopDisabledByEnv(t *testing.T) {
	env := setupLocalEnv(t, `{"projectId":"prj_123","orgId":"team_123"}`)
	require.NoError(t, os.WriteFile(filepath.Join(env.cliDir, "config.json"), []byte(`{"dpopLogin":true}`), 0o600))
	t.Setenv("__VERCEL_FF_DPOP", "0")

	fresh := makeJWT(time.Now().Add(time.Hour))
	legacyCalls := setupLegacyServer(t, "source=vercel-oidc-refresh&teamId=team_123", fresh)

	got, err := GetToken(context.Background(), nil)
	require.NoError(t, err)
	assert.Equal(t, fresh, got)
	assert.Equal(t, int32(1), legacyCalls.Load())
}

func TestGetTokenRejectsFlagInjectionInProjectAndTeamIDs(t *testing.T) {
	tests := []struct {
		name        string
		projectJSON string
		wantErr     string
	}{
		{name: "flag in projectId", projectJSON: `{"projectId":"--api=https://evil.example"}`, wantErr: "invalid project ID"},
		{name: "path traversal in projectId", projectJSON: `{"projectId":"../escape"}`, wantErr: "invalid project ID"},
		{name: "flag in orgId", projectJSON: `{"projectId":"prj_123","orgId":"--token=evil"}`, wantErr: "invalid team ID"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := setupLocalEnv(t, tc.projectJSON)
			argsLog := installFakeCLI(t, filepath.Join(env.binDir, "vercel"), `{"token":"ignored"}`, "", 0)

			_, err := GetToken(context.Background(), nil)
			require.ErrorContains(t, err, tc.wantErr)

			_, statErr := os.Stat(argsLog)
			assert.True(t, os.IsNotExist(statErr), "CLI should not run for invalid IDs")
		})
	}
}

func TestGetTokenDoesNotRunCLIFromCheckoutOrNodeModulesBin(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell and symlink test is unix-only")
	}

	for _, mode := range []string{"checkout-entry", "symlink-to-checkout", "node-modules-bin"} {
		t.Run(mode, func(t *testing.T) {
			env := setupLocalEnv(t, `{"projectId":"prj_123","orgId":"team_123"}`)
			require.NoError(t, os.MkdirAll(filepath.Join(env.projectDir, ".git"), 0o700))
			nested := filepath.Join(env.projectDir, "nested")
			require.NoError(t, os.MkdirAll(nested, 0o700))
			t.Chdir(nested)

			fresh := makeJWT(time.Now().Add(time.Hour))
			legacyCalls := setupLegacyServer(t, "source=vercel-oidc-refresh&teamId=team_123", fresh)

			var untrusted string

			switch mode {
			case "checkout-entry":
				untrusted = filepath.Join(env.projectDir, "bin", "vercel")
				t.Setenv("PATH", filepath.Dir(untrusted))
			case "symlink-to-checkout":
				untrusted = filepath.Join(env.projectDir, "bin", "vercel")
			case "node-modules-bin":
				untrusted = filepath.Join(env.root, "external", "node_modules", ".bin", "vercel")
				t.Setenv("PATH", filepath.Dir(untrusted))
			}

			argsLog := installFakeCLI(t, untrusted, fmt.Sprintf(`{"token":%q}`, fresh), "", 0)
			if mode == "symlink-to-checkout" {
				require.NoError(t, os.Symlink(untrusted, filepath.Join(env.binDir, "vercel")))
			}

			got, err := GetToken(context.Background(), nil)
			require.NoError(t, err)
			assert.Equal(t, fresh, got)
			assert.Equal(t, int32(1), legacyCalls.Load())

			_, statErr := os.Stat(argsLog)
			assert.True(t, os.IsNotExist(statErr), "untrusted CLI should never execute")
		})
	}
}

func TestGetTokenPreservesCLIShimName(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shim symlink test is unix-only")
	}

	env := setupLocalEnv(t, `{"projectId":"prj_123","orgId":"team_123"}`)
	fresh := makeJWT(time.Now().Add(time.Hour))
	legacyCalls := setupLegacyServer(t, "source=vercel-oidc-refresh&teamId=team_123", fresh)

	shim := filepath.Join(env.root, "mise-shim")
	script := fmt.Sprintf("#!/bin/sh\n[ \"${0##*/}\" = vercel ] || exit 1\nprintf '%%s' %s\n", shellQuote(fmt.Sprintf(`{"token":%q}`, fresh)))
	require.NoError(t, os.WriteFile(shim, []byte(script), 0o700)) // #nosec G306
	require.NoError(t, os.Symlink(shim, filepath.Join(env.binDir, "vercel")))

	got, err := GetToken(context.Background(), nil)
	require.NoError(t, err)
	assert.Equal(t, fresh, got)
	assert.Equal(t, int32(0), legacyCalls.Load())
}

func TestGetTokenRejectsInvalidCLIOutputWithoutFallbackOrCaching(t *testing.T) {
	tests := []struct {
		name    string
		stdout  string
		wantErr string
	}{
		{name: "invalid JSON", stdout: "not JSON", wantErr: "invalid JSON"},
		{name: "empty stdout", stdout: "", wantErr: "invalid JSON"},
		{name: "non-string token", stdout: `{"token":7}`, wantErr: "valid token string"},
		{name: "empty token", stdout: `{"token":""}`, wantErr: "valid token string"},
		{name: "blank token", stdout: `{"token":"   "}`, wantErr: "valid token string"},
		{name: "nul token", stdout: `{"token":"header.e30.sig\u0000"}`, wantErr: "valid token string"},
		{name: "unparseable jwt", stdout: `{"token":"not-a-jwt"}`, wantErr: "invalid OIDC token"},
		{name: "missing exp", stdout: fmt.Sprintf(`{"token":%q}`, makeJWTWithPayload(`{}`)), wantErr: "invalid OIDC token"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := setupLocalEnv(t, `{"projectId":"prj_123","orgId":"team_123"}`)
			fresh := makeJWT(time.Now().Add(time.Hour))
			legacyCalls := setupLegacyServer(t, "source=vercel-oidc-refresh&teamId=team_123", fresh)
			installFakeCLI(t, filepath.Join(env.binDir, "vercel"), tc.stdout, "", 0)

			_, err := GetToken(context.Background(), nil)
			require.ErrorContains(t, err, tc.wantErr)
			assert.Equal(t, int32(0), legacyCalls.Load())

			cached, loadErr := loadCachedToken("prj_123")
			require.NoError(t, loadErr)
			assert.Empty(t, cached)
		})
	}
}

func TestGetTokenDoesNotFallbackOnSignalOrContextTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX signal test is unix-only")
	}

	t.Run("terminated by signal", func(t *testing.T) {
		env := setupLocalEnv(t, `{"projectId":"prj_123","orgId":"team_123"}`)
		fresh := makeJWT(time.Now().Add(time.Hour))
		legacyCalls := setupLegacyServer(t, "source=vercel-oidc-refresh&teamId=team_123", fresh)

		cliPath := filepath.Join(env.binDir, "vercel")
		require.NoError(t, os.WriteFile(cliPath, []byte("#!/bin/sh\nkill -TERM \"$$\"\n"), 0o700)) // #nosec G306

		_, err := GetToken(context.Background(), nil)
		require.ErrorContains(t, err, "terminated")
		assert.Equal(t, int32(0), legacyCalls.Load())
	})

	t.Run("context deadline exceeded on CLI", func(t *testing.T) {
		env := setupLocalEnv(t, `{"projectId":"prj_123","orgId":"team_123"}`)
		fresh := makeJWT(time.Now().Add(time.Hour))
		legacyCalls := setupLegacyServer(t, "source=vercel-oidc-refresh&teamId=team_123", fresh)

		cliPath := filepath.Join(env.binDir, "vercel")
		require.NoError(t, os.WriteFile(cliPath, []byte("#!/bin/sh\nsleep 5\n"), 0o700)) // #nosec G306

		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()

		_, err := GetToken(ctx, nil)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, int32(0), legacyCalls.Load())
	})

	t.Run("context canceled on legacy HTTP", func(t *testing.T) {
		setupLocalEnv(t, `{"projectId":"prj_123","orgId":"team_123"}`)

		srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}))
		defer srv.Close()

		origBase := apiBaseURL
		origClient := apiHTTPClient
		apiBaseURL = srv.URL + "/" + "v1"
		apiHTTPClient = srv.Client()

		defer func() {
			apiBaseURL = origBase
			apiHTTPClient = origClient
		}()

		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()

		_, err := GetToken(ctx, nil)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})
}

func TestGetTokenLegacyHTTPRejectsRedirectsAndErrors(t *testing.T) {
	t.Run("does not follow redirects", func(t *testing.T) {
		setupLocalEnv(t, `{"projectId":"prj_123","orgId":"team_123"}`)

		var targetHits atomic.Int32

		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			targetHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer target.Close()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL, http.StatusFound)
		}))
		defer srv.Close()

		origBase := apiBaseURL
		origClient := apiHTTPClient
		apiBaseURL = srv.URL + "/" + "v1"
		apiHTTPClient = srv.Client()

		defer func() {
			apiBaseURL = origBase
			apiHTTPClient = origClient
		}()

		_, err := GetToken(context.Background(), nil)
		require.ErrorContains(t, err, "302")
		assert.Equal(t, int32(0), targetHits.Load())
	})
}

func TestGetTokenDoesNotFallbackOnLaunchError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX exec format test is unix-only")
	}

	env := setupLocalEnv(t, `{"projectId":"prj_123","orgId":"team_123"}`)
	fresh := makeJWT(time.Now().Add(time.Hour))
	legacyCalls := setupLegacyServer(t, "source=vercel-oidc-refresh&teamId=team_123", fresh)

	// Executable file with invalid binary header triggers ENOEXEC (launch error, not ENOENT).
	cliPath := filepath.Join(env.binDir, "vercel")
	require.NoError(t, os.WriteFile(cliPath, []byte{0x00, 0x01, 0x02, 0x03}, 0o700)) // #nosec G306

	_, err := GetToken(context.Background(), nil)
	require.ErrorContains(t, err, "could not run `vercel project token`")
	assert.Equal(t, int32(0), legacyCalls.Load())
}

func ptr[T any](v T) *T {
	return &v
}
