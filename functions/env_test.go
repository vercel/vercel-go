package functions_test

import (
	"testing"

	"github.com/vercel/vercel-go/functions"
)

func TestEnvironmentVariables(t *testing.T) {
	values := map[string]string{
		"VERCEL":                          "1",
		"CI":                              "true",
		"VERCEL_ENV":                      "preview",
		"VERCEL_URL":                      "deployment.vercel.app",
		"VERCEL_BRANCH_URL":               "branch.vercel.app",
		"VERCEL_PROJECT_PRODUCTION_URL":   "example.com",
		"VERCEL_REGION":                   "iad1",
		"VERCEL_DEPLOYMENT_ID":            "dpl_example",
		"VERCEL_SKEW_PROTECTION_ENABLED":  "1",
		"VERCEL_AUTOMATION_BYPASS_SECRET": "test-only-secret",
		"VERCEL_GIT_PROVIDER":             "github",
		"VERCEL_GIT_REPO_SLUG":            "repo",
		"VERCEL_GIT_REPO_OWNER":           "owner",
		"VERCEL_GIT_REPO_ID":              "123",
		"VERCEL_GIT_COMMIT_REF":           "feature/context",
		"VERCEL_GIT_COMMIT_SHA":           "abc123",
		"VERCEL_GIT_COMMIT_MESSAGE":       "Add context helpers",
		"VERCEL_GIT_COMMIT_AUTHOR_LOGIN":  "contributor",
		"VERCEL_GIT_COMMIT_AUTHOR_NAME":   "Example Developer",
		"VERCEL_GIT_PREVIOUS_SHA":         "def456",
		"VERCEL_GIT_PULL_REQUEST_ID":      "42",
	}
	want := functions.Env{
		Vercel: "1", CI: "true", DeploymentEnv: "preview",
		URL: "deployment.vercel.app", BranchURL: "branch.vercel.app", ProjectProductionURL: "example.com",
		Region: "iad1", DeploymentID: "dpl_example", SkewProtectionEnabled: "1", AutomationBypassSecret: "test-only-secret",
		GitProvider: "github", GitRepoSlug: "repo", GitRepoOwner: "owner", GitRepoID: "123",
		GitCommitRef: "feature/context", GitCommitSHA: "abc123", GitCommitMessage: "Add context helpers",
		GitCommitAuthorLogin: "contributor", GitCommitAuthorName: "Example Developer", GitPreviousSHA: "def456", GitPullRequestID: "42",
	}
	if got := functions.EnvFrom(values); got != want {
		t.Fatalf("EnvFrom() = %+v; want %+v", got, want)
	}
	for key, value := range values {
		t.Setenv(key, value)
	}
	snapshot := functions.GetEnv()
	if snapshot != want {
		t.Fatalf("GetEnv() = %+v; want %+v", snapshot, want)
	}
	if got := functions.EnvFrom(nil); got != (functions.Env{}) {
		t.Fatal("EnvFrom(nil) read process environment")
	}
	for key := range values {
		t.Setenv(key, "")
		values[key] = ""
	}
	if got := functions.GetEnv(); got != (functions.Env{}) {
		t.Fatalf("GetEnv() with empty variables = %+v", got)
	}
	if got := functions.EnvFrom(values); got != (functions.Env{}) {
		t.Fatalf("EnvFrom() with empty variables = %+v", got)
	}
	if snapshot != want {
		t.Fatal("environment mutation changed snapshot")
	}
}

func TestEnvFromPreservesValues(t *testing.T) {
	values := map[string]string{"CI": "0", "VERCEL_GIT_PULL_REQUEST_ID": "001", "VERCEL_GIT_COMMIT_MESSAGE": "  message\n"}
	snapshot := functions.EnvFrom(values)
	values["CI"] = "1"
	if snapshot.CI != "0" || snapshot.GitPullRequestID != "001" || snapshot.GitCommitMessage != "  message\n" {
		t.Fatalf("values were coerced or snapshot mutated: %+v", snapshot)
	}
}
