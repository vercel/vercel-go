package functions

import "os"

// Env is a snapshot of Vercel system environment variables. Values remain
// strings, including flags such as Vercel, CI, and SkewProtectionEnabled.
// Unset and empty variables both produce an empty string.
//
// Env includes AutomationBypassSecret. Do not log or serialize the entire value.
type Env struct {
	Vercel                 string // VERCEL
	CI                     string // CI
	DeploymentEnv          string // VERCEL_ENV
	URL                    string // VERCEL_URL, without a URL scheme
	BranchURL              string // VERCEL_BRANCH_URL, without a URL scheme
	ProjectProductionURL   string // VERCEL_PROJECT_PRODUCTION_URL, without a URL scheme
	Region                 string // VERCEL_REGION, the function's execution region
	DeploymentID           string // VERCEL_DEPLOYMENT_ID
	SkewProtectionEnabled  string // VERCEL_SKEW_PROTECTION_ENABLED
	AutomationBypassSecret string // VERCEL_AUTOMATION_BYPASS_SECRET
	GitProvider            string // VERCEL_GIT_PROVIDER
	GitRepoSlug            string // VERCEL_GIT_REPO_SLUG
	GitRepoOwner           string // VERCEL_GIT_REPO_OWNER
	GitRepoID              string // VERCEL_GIT_REPO_ID
	GitCommitRef           string // VERCEL_GIT_COMMIT_REF
	GitCommitSHA           string // VERCEL_GIT_COMMIT_SHA
	GitCommitMessage       string // VERCEL_GIT_COMMIT_MESSAGE
	GitCommitAuthorLogin   string // VERCEL_GIT_COMMIT_AUTHOR_LOGIN
	GitCommitAuthorName    string // VERCEL_GIT_COMMIT_AUTHOR_NAME
	GitPreviousSHA         string // VERCEL_GIT_PREVIOUS_SHA
	GitPullRequestID       string // VERCEL_GIT_PULL_REQUEST_ID
}

// GetEnv reads the current process environment on every call.
func GetEnv() Env {
	return readEnv(os.Getenv)
}

// EnvFrom reads system environment variables from values without consulting the
// process environment. A nil map produces an empty Env.
func EnvFrom(values map[string]string) Env {
	return readEnv(func(key string) string { return values[key] })
}

func readEnv(get func(string) string) Env {
	return Env{
		Vercel:                 get("VERCEL"),
		CI:                     get("CI"),
		DeploymentEnv:          get("VERCEL_ENV"),
		URL:                    get("VERCEL_URL"),
		BranchURL:              get("VERCEL_BRANCH_URL"),
		ProjectProductionURL:   get("VERCEL_PROJECT_PRODUCTION_URL"),
		Region:                 get("VERCEL_REGION"),
		DeploymentID:           get("VERCEL_DEPLOYMENT_ID"),
		SkewProtectionEnabled:  get("VERCEL_SKEW_PROTECTION_ENABLED"),
		AutomationBypassSecret: get("VERCEL_AUTOMATION_BYPASS_SECRET"),
		GitProvider:            get("VERCEL_GIT_PROVIDER"),
		GitRepoSlug:            get("VERCEL_GIT_REPO_SLUG"),
		GitRepoOwner:           get("VERCEL_GIT_REPO_OWNER"),
		GitRepoID:              get("VERCEL_GIT_REPO_ID"),
		GitCommitRef:           get("VERCEL_GIT_COMMIT_REF"),
		GitCommitSHA:           get("VERCEL_GIT_COMMIT_SHA"),
		GitCommitMessage:       get("VERCEL_GIT_COMMIT_MESSAGE"),
		GitCommitAuthorLogin:   get("VERCEL_GIT_COMMIT_AUTHOR_LOGIN"),
		GitCommitAuthorName:    get("VERCEL_GIT_COMMIT_AUTHOR_NAME"),
		GitPreviousSHA:         get("VERCEL_GIT_PREVIOUS_SHA"),
		GitPullRequestID:       get("VERCEL_GIT_PULL_REQUEST_ID"),
	}
}
