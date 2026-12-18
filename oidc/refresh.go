package oidc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

const (
	// cacheExpiryBuffer treats a cached local token as expired when it has less than 15 minutes left,
	// matching the 15-minute refresh buffer in @vercel/oidc and vercel-py.
	cacheExpiryBuffer = 15 * time.Minute

	defaultRefreshTimeout = 30 * time.Second
	maxAPIResponseBytes   = 64 * 1024
)

// apiBaseURL and apiHTTPClient are overridden only by package-internal tests.
var (
	apiBaseURL    = "https://api.vercel.com/v1"
	apiHTTPClient = http.DefaultClient
)

// cliIDPattern matches project and team IDs and slugs (e.g. prj_abc, team_abc, my-app).
// Values come from .vercel/project.json and are passed to the CLI and URLs; rejecting anything
// else prevents CLI flag injection (such as --api=...) and path traversal.
var cliIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

type projectInfo struct {
	ProjectID string
	TeamID    string
}

type cachedTokenFile struct {
	Token string `json:"token"`
}

// cliUnavailableError reports that the Vercel CLI was missing or exited with a positive status code,
// which is the only condition that allows falling back to legacy auth.json bearer refresh.
type cliUnavailableError struct {
	err error
}

func (e *cliUnavailableError) Error() string {
	return e.err.Error()
}

func (e *cliUnavailableError) Unwrap() error {
	return e.err
}

// tryLocalRefresh refreshes a local OIDC token if a linked .vercel project exists above cwd.
// When no .vercel/project.json is found, it returns fallbackErr unchanged so non-local callers
// continue to see ErrNoToken or the original expiry error.
func tryLocalRefresh(ctx context.Context, fallbackErr error) (string, error) {
	project, found, err := findProjectInfo()
	if err != nil {
		return "", err
	}

	if !found {
		return "", fallbackErr
	}

	return refreshLocalToken(ctx, project)
}

func refreshLocalToken(ctx context.Context, project projectInfo) (string, error) {
	err := validateCLIID(project.ProjectID, "project")
	if err != nil {
		return "", err
	}

	if project.TeamID != "" {
		err = validateCLIID(project.TeamID, "team")
		if err != nil {
			return "", err
		}
	}

	cached, err := loadCachedToken(project.ProjectID)
	if err != nil {
		return "", err
	}

	if cached != "" && isUsableCachedToken(cached) {
		return cached, nil
	}

	token, err := getTokenFromCLI(ctx, project)
	if err != nil {
		var cliErr *cliUnavailableError
		if !errors.As(err, &cliErr) {
			return "", err
		}

		dataDir, dirErr := getVercelCLIDataDir()
		if dirErr != nil {
			return "", err
		}

		cliOnly, reqErr := requiresCLILogin(dataDir)
		if reqErr != nil {
			return "", reqErr
		}

		if cliOnly {
			return "", err
		}

		authToken := readAuthToken(dataDir)
		if authToken == "" {
			return "", err
		}

		token, err = fetchTokenLegacyHTTP(ctx, authToken, project)
		if err != nil {
			return "", err
		}
	}

	err = saveCachedToken(project.ProjectID, token)
	if err != nil {
		return "", err
	}

	return token, nil
}

func validateCLIID(value, kind string) error {
	if !cliIDPattern.MatchString(value) {
		return fmt.Errorf("invalid %s ID or name %q: try re-linking with `vercel link`", kind, value)
	}

	return nil
}

func findRootDir(start string) string {
	dir, err := filepath.Abs(start)
	if err != nil {
		return ""
	}

	for {
		info, statErr := os.Stat(filepath.Join(dir, ".vercel"))
		if statErr == nil && info.IsDir() {
			return dir
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}

		dir = parent
	}
}

// findProjectInfo walks up from cwd looking for .vercel/project.json.
// It returns found=false when there is no linked project in any ancestor directory.
func findProjectInfo() (projectInfo, bool, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return projectInfo{}, false, fmt.Errorf("determine working directory: %w", err)
	}

	root := findRootDir(cwd)
	if root == "" {
		return projectInfo{}, false, nil
	}

	projectPath := filepath.Join(root, ".vercel", "project.json")

	// #nosec G304 G703 -- path is resolved by walking up from cwd to .vercel/project.json
	data, err := os.ReadFile(projectPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return projectInfo{}, false, nil
		}

		return projectInfo{}, false, fmt.Errorf("read %s: %w", projectPath, err)
	}

	var raw struct {
		ProjectID any `json:"projectId"`
		OrgID     any `json:"orgId"`
	}

	err = json.Unmarshal(stripUTF8BOM(data), &raw)
	if err != nil {
		return projectInfo{}, false, fmt.Errorf("parse %s: %w", projectPath, err)
	}

	projectID, ok := raw.ProjectID.(string)
	if !ok || projectID == "" {
		return projectInfo{}, false, fmt.Errorf("expected a string-valued projectId in %s: try re-linking with `vercel link`", projectPath)
	}

	teamID, _ := raw.OrgID.(string)

	return projectInfo{
		ProjectID: projectID,
		TeamID:    teamID,
	}, true, nil
}

func userDataDir() (string, error) {
	if runtime.GOOS == "windows" {
		if localAppData := os.Getenv("LOCALAPPDATA"); localAppData != "" {
			return localAppData, nil
		}

		return "", errors.New("LOCALAPPDATA is not set")
	}

	if xdgDataHome := os.Getenv("XDG_DATA_HOME"); xdgDataHome != "" {
		return xdgDataHome, nil
	}

	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", errors.New("unable to determine user home directory")
	}

	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Application Support"), nil
	}

	return filepath.Join(home, ".local", "share"), nil
}

func tokenCachePath(projectID string) (string, error) {
	err := validateCLIID(projectID, "project")
	if err != nil {
		return "", err
	}

	base, err := userDataDir()
	if err != nil {
		return "", fmt.Errorf("unable to find user data directory: %w", err)
	}

	return filepath.Join(base, "com.vercel.token", projectID+".json"), nil
}

func loadCachedToken(projectID string) (string, error) {
	path, err := tokenCachePath(projectID)
	if err != nil {
		return "", err
	}

	// #nosec G304 G703 -- projectID is validated by cliIDPattern
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}

		return "", fmt.Errorf("read cached OIDC token: %w", err)
	}

	return parseCachedToken(data), nil
}

func parseCachedToken(data []byte) string {
	var cached cachedTokenFile

	err := json.Unmarshal(data, &cached)
	if err != nil {
		return ""
	}

	return cached.Token
}

func saveCachedToken(projectID, token string) error {
	path, err := tokenCachePath(projectID)
	if err != nil {
		return err
	}

	dir := filepath.Dir(path)

	err = os.MkdirAll(dir, 0o700)
	if err != nil {
		return fmt.Errorf("create OIDC token cache directory: %w", err)
	}

	payload, err := json.Marshal(cachedTokenFile{Token: token})
	if err != nil {
		return fmt.Errorf("encode OIDC token cache: %w", err)
	}

	tmp, err := os.CreateTemp(dir, "."+projectID+".*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary OIDC token cache file: %w", err)
	}

	tmpName := tmp.Name()
	cleanup := true

	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	err = tmp.Chmod(0o600)
	if err != nil {
		_ = tmp.Close()

		return fmt.Errorf("set permissions on OIDC token cache file: %w", err)
	}

	_, err = tmp.Write(payload)
	if err != nil {
		_ = tmp.Close()

		return fmt.Errorf("write OIDC token cache file: %w", err)
	}

	err = tmp.Close()
	if err != nil {
		return fmt.Errorf("close OIDC token cache file: %w", err)
	}

	err = os.Rename(tmpName, path)
	if err != nil {
		return fmt.Errorf("save OIDC token cache file: %w", err)
	}

	cleanup = false

	return nil
}

func isUsableCachedToken(token string) bool {
	if validateRefreshedToken(token) != nil {
		return false
	}

	expiresAt, err := expiry(token)
	if err != nil || expiresAt.IsZero() {
		return false
	}

	return time.Now().Add(cacheExpiryBuffer).Before(expiresAt)
}

// validateRefreshedToken ensures a refreshed token is non-blank, has no NUL bytes,
// is a valid 3-segment JWT, and carries a numeric finite exp claim.
func validateRefreshedToken(token string) error {
	if strings.TrimSpace(token) == "" || strings.ContainsRune(token, 0) {
		return errors.New("`vercel project token` did not return a valid token string")
	}

	expiresAt, err := expiry(token)
	if err != nil || expiresAt.IsZero() {
		return errors.New("`vercel project token` returned an invalid OIDC token")
	}

	return nil
}

// findCLIPath locates the Vercel CLI on PATH while excluding entries inside the current
// git checkout (or project root) and any node_modules/.bin directory.
// It returns the un-dereferenced shim path so multi-tool shims such as mise preserve argv[0],
// along with the sanitized PATH for the child process.
func findCLIPath() (string, string) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", ""
	}

	checkout := findCheckoutRoot(cwd)
	checkoutReal := evalSymlinksOrClean(checkout)

	rawPath := os.Getenv("PATH")

	var safeEntries []string

	for _, entry := range filepath.SplitList(rawPath) {
		if entry == "" || !filepath.IsAbs(entry) {
			continue
		}

		cleanEntry := filepath.Clean(entry)
		realEntry := evalSymlinksOrClean(cleanEntry)

		if isUntrustedDir(cleanEntry, checkout) || isUntrustedDir(realEntry, checkoutReal) {
			continue
		}

		safeEntries = append(safeEntries, cleanEntry)
	}

	sanitizedPath := strings.Join(safeEntries, string(os.PathListSeparator))

	names := []string{"vercel"}
	if runtime.GOOS == "windows" {
		names = []string{"vercel.cmd", "vercel.exe", "vercel"}
	}

	for _, name := range names {
		for _, dir := range safeEntries {
			candidate := filepath.Join(dir, name)
			if !isExecutableFile(candidate) {
				continue
			}

			resolved := evalSymlinksOrClean(candidate)
			if isWithinDir(resolved, checkout) || isWithinDir(resolved, checkoutReal) {
				continue
			}

			return candidate, sanitizedPath
		}
	}

	return "", sanitizedPath
}

func findCheckoutRoot(cwd string) string {
	dir, err := filepath.Abs(cwd)
	if err != nil {
		return cwd
	}

	cur := dir

	for {
		_, statErr := os.Stat(filepath.Join(cur, ".git"))
		if statErr == nil {
			return cur
		}

		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}

		cur = parent
	}

	if root := findRootDir(dir); root != "" {
		return root
	}

	return dir
}

func evalSymlinksOrClean(path string) string {
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil {
		return filepath.Clean(resolved)
	}

	return filepath.Clean(path)
}

func isUntrustedDir(dir, checkout string) bool {
	if isWithinDir(dir, checkout) {
		return true
	}

	return filepath.Base(dir) == ".bin" && filepath.Base(filepath.Dir(dir)) == "node_modules"
}

func isWithinDir(path, root string) bool {
	if root == "" {
		return false
	}

	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}

	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func isExecutableFile(path string) bool {
	// #nosec G703 -- path is an absolute PATH entry combined with a fixed vercel executable name
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}

	if runtime.GOOS == "windows" {
		return true
	}

	return info.Mode().Perm()&0o111 != 0
}

func getTokenFromCLI(ctx context.Context, project projectInfo) (string, error) {
	err := ctx.Err()
	if err != nil {
		return "", fmt.Errorf("could not run `vercel project token`: %w", err)
	}

	binary, sanitizedPath := findCLIPath()
	if binary == "" {
		return "", &cliUnavailableError{err: errors.New("vercel CLI not found on PATH")}
	}

	args := []string{"project", "token", project.ProjectID, "--format=json"}
	if project.TeamID != "" {
		args = append(args, "--scope", project.TeamID)
	}

	cmdCtx := ctx

	var cancel context.CancelFunc

	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		cmdCtx, cancel = context.WithTimeout(ctx, defaultRefreshTimeout)
		defer cancel()
	}

	// #nosec G204 -- binary is resolved from non-checkout PATH and args are validated by cliIDPattern
	cmd := exec.CommandContext(cmdCtx, binary, args...)
	cmd.Env = replacePathEnv(os.Environ(), sanitizedPath)
	cmd.Stdin = nil

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err = cmd.Run()
	if err != nil {
		if cmdCtx.Err() != nil {
			return "", fmt.Errorf("could not run `vercel project token`: %w", cmdCtx.Err())
		}

		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code := exitErr.ExitCode()
			if code > 0 {
				detail := strings.TrimSpace(stderr.String())
				if detail != "" {
					return "", &cliUnavailableError{
						err: fmt.Errorf("`vercel project token` failed (exit code %d): %s", code, detail),
					}
				}

				return "", &cliUnavailableError{
					err: fmt.Errorf("`vercel project token` failed (exit code %d)", code),
				}
			}

			return "", fmt.Errorf("`vercel project token` was terminated: %w", err)
		}

		if errors.Is(err, os.ErrNotExist) || errors.Is(err, exec.ErrNotFound) {
			return "", &cliUnavailableError{
				err: fmt.Errorf("vercel CLI could not be found: %w", err),
			}
		}

		return "", fmt.Errorf("could not run `vercel project token`: %w", err)
	}

	var raw map[string]any

	err = json.Unmarshal(stdout.Bytes(), &raw)
	if err != nil {
		return "", errors.New("`vercel project token` returned invalid JSON")
	}

	tokenVal, ok := raw["token"].(string)
	if !ok {
		return "", errors.New("`vercel project token` did not return a valid token string")
	}

	err = validateRefreshedToken(tokenVal)
	if err != nil {
		return "", err
	}

	return tokenVal, nil
}

func replacePathEnv(environ []string, newPath string) []string {
	result := make([]string, 0, len(environ)+1)
	replaced := false

	for _, kv := range environ {
		key, _, ok := strings.Cut(kv, "=")
		if ok && (key == "PATH" || (runtime.GOOS == "windows" && strings.EqualFold(key, "PATH"))) {
			if !replaced {
				result = append(result, key+"="+newPath)
				replaced = true
			}

			continue
		}

		result = append(result, kv)
	}

	if !replaced {
		result = append(result, "PATH="+newPath)
	}

	return result
}

func getVercelCLIDataDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("determine user home directory: %w", err)
	}

	xdgHome := os.Getenv("XDG_DATA_HOME")

	appData := os.Getenv("APPDATA")
	if appData == "" {
		appData = filepath.Join(home, "AppData", "Roaming")
	}

	var primary string

	switch {
	case xdgHome != "":
		primary = filepath.Join(xdgHome, "com.vercel.cli")
	case runtime.GOOS == "windows":
		primary = filepath.Join(appData, "com.vercel.cli", "Data")
	default:
		base, baseErr := userDataDir()
		if baseErr != nil || base == "" {
			base = home
		}

		primary = filepath.Join(base, "com.vercel.cli")
	}

	var shared []string

	if rawShared := os.Getenv("XDG_DATA_DIRS"); rawShared != "" {
		for _, p := range filepath.SplitList(rawShared) {
			if p != "" {
				shared = append(shared, p)
			}
		}
	}

	candidates := make([]string, 0, 4+2*len(shared))
	candidates = append(candidates, primary)

	for _, p := range shared {
		candidates = append(candidates, filepath.Join(p, "com.vercel.cli"))
	}

	if runtime.GOOS == "windows" && xdgHome == "" {
		candidates = append(candidates, filepath.Join(appData, "xdg.data", "com.vercel.cli"))
	}

	candidates = append(candidates, filepath.Join(home, ".now"))

	if runtime.GOOS == "windows" && xdgHome == "" {
		candidates = append(candidates, filepath.Join(appData, "now", "Data"))
	} else {
		candidates = append(candidates, filepath.Join(filepath.Dir(primary), "now"))
	}

	for _, p := range shared {
		candidates = append(candidates, filepath.Join(p, "now"))
	}

	if runtime.GOOS == "windows" {
		if localAppData := os.Getenv("LOCALAPPDATA"); localAppData != "" {
			candidates = append(candidates, filepath.Join(localAppData, "com.vercel.cli"))
		}
	}

	for _, candidate := range candidates {
		// #nosec G703 -- candidate is a standard OS data directory for com.vercel.cli or now
		info, statErr := os.Stat(candidate)
		if statErr == nil && info.IsDir() {
			return candidate, nil
		}
	}

	return primary, nil
}

func readJSONObjectFile(path string) (map[string]any, error) {
	// #nosec G304 G703 -- path is constructed from user CLI data dir and fixed filename
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]any{}, nil
		}

		return nil, fmt.Errorf("read %s: %w", path, err)
	}

	var decoded any

	err = json.Unmarshal(stripUTF8BOM(data), &decoded)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}

	obj, ok := decoded.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("expected a JSON object in %s", path)
	}

	return obj, nil
}

func stripUTF8BOM(data []byte) []byte {
	return bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
}

func requiresCLILogin(dataDir string) (bool, error) {
	dpopFlag := os.Getenv("__VERCEL_FF_DPOP")
	override, hasOverride := os.LookupEnv("VERCEL_TOKEN_STORAGE")

	if dpopFlag == "1" || override == "keyring" {
		return true, nil
	}

	var config map[string]any

	if !hasOverride || dpopFlag != "0" {
		var err error

		config, err = readJSONObjectFile(filepath.Join(dataDir, "config.json"))
		if err != nil {
			return false, err
		}
	}

	configuredStorage := "file"

	if rawStorage, exists := config["credStorage"]; exists && rawStorage != nil {
		s, ok := rawStorage.(string)
		if !ok || !isValidCredStorage(s) {
			return false, errors.New("invalid credStorage in Vercel CLI config: expected file, keyring, or auto")
		}

		configuredStorage = s
	}

	storage := configuredStorage
	if hasOverride {
		if !isValidCredStorage(override) {
			return false, errors.New("invalid VERCEL_TOKEN_STORAGE: expected file, keyring, or auto")
		}

		storage = override
	}

	savedDpop := false

	if rawDpop, exists := config["dpopLogin"]; exists && rawDpop != nil {
		b, ok := rawDpop.(bool)
		if !ok {
			return false, errors.New("invalid dpopLogin in Vercel CLI config: expected a boolean")
		}

		savedDpop = b
	}

	if storage == "keyring" || (dpopFlag != "0" && savedDpop) {
		return true, nil
	}

	if storage == "auto" {
		return !hasFileAuthCredentials(dataDir), nil
	}

	return false, nil
}

func hasFileAuthCredentials(dataDir string) bool {
	auth, err := readJSONObjectFile(filepath.Join(dataDir, "auth.json"))
	if err != nil {
		return false
	}

	tokenStr, _ := auth["token"].(string)
	refreshStr, _ := auth["refreshToken"].(string)

	return tokenStr != "" || refreshStr != ""
}

func isValidCredStorage(v string) bool {
	return v == "file" || v == "keyring" || v == "auto"
}

func readAuthToken(dataDir string) string {
	auth, err := readJSONObjectFile(filepath.Join(dataDir, "auth.json"))
	if err != nil {
		return ""
	}

	token, _ := auth["token"].(string)

	return token
}

func fetchTokenLegacyHTTP(ctx context.Context, authToken string, project projectInfo) (string, error) {
	endpoint := fmt.Sprintf(
		"%s/projects/%s/token?source=vercel-oidc-refresh",
		strings.TrimRight(apiBaseURL, "/"),
		url.PathEscape(project.ProjectID),
	)
	if project.TeamID != "" {
		endpoint += "&teamId=" + url.QueryEscape(project.TeamID)
	}

	reqCtx := ctx

	var cancel context.CancelFunc

	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		reqCtx, cancel = context.WithTimeout(ctx, defaultRefreshTimeout)
		defer cancel()
	}

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, http.NoBody)
	if err != nil {
		return "", fmt.Errorf("create OIDC refresh request: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+authToken)

	// Copy the client so we never mutate the shared client and never follow redirects with a bearer token.
	client := *apiHTTPClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}

	// #nosec G704 -- endpoint targets Vercel's API base URL with validated path/query parameters
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("refresh OIDC token: %w", err)
	}

	defer func() {
		_ = resp.Body.Close()
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes))
	if err != nil {
		return "", fmt.Errorf("read OIDC refresh response: %w", err)
	}

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return "", fmt.Errorf("refresh OIDC token failed with HTTP status %s", resp.Status)
	}

	var decoded map[string]any

	err = json.Unmarshal(body, &decoded)
	if err != nil {
		return "", fmt.Errorf("decode OIDC refresh response: %w", err)
	}

	tokenVal, ok := decoded["token"].(string)
	if !ok || strings.TrimSpace(tokenVal) == "" || strings.ContainsRune(tokenVal, 0) {
		return "", errors.New("OIDC refresh response did not contain a valid token string")
	}

	expiresAt, err := expiry(tokenVal)
	if err != nil || expiresAt.IsZero() {
		return "", errors.New("OIDC refresh response returned an invalid OIDC token")
	}

	return tokenVal, nil
}
