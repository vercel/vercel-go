#!/usr/bin/env bash
#
# Resolves the Vercel deployment built from one commit and waits until its app answers.
#
# Vercel deploys this repository on its own, so the workflow has to discover the URL after the
# fact. The generated commit URL embeds a random hash rather than the commit SHA, so the URL is
# read from the GitHub deployment statuses for that exact commit instead of being derived from it.
# The app then has to report the same commit before its tests may run, which rules out testing a
# deployment that was built from different code.
#
# Inputs, all through the environment:
#   GITHUB_REPOSITORY   owner/name of this repository
#   GITHUB_TOKEN        token with deployments:read
#   COMMIT_SHA          commit whose deployment is wanted
#   GITHUB_OUTPUT       step output file that receives "url"
#   APP_URL_OVERRIDE    optional fixed URL, which skips discovery
#   TRUSTED_OIDC_TOKEN  OIDC token proving this workload to Vercel Deployment Protection
#   DEPLOYMENT_TIMEOUT  optional seconds to wait for a successful deployment, default 900
#   HEALTH_TIMEOUT      optional seconds to wait for the app to answer, default 180

set -euo pipefail

: "${GITHUB_REPOSITORY:?GITHUB_REPOSITORY is required}"
: "${COMMIT_SHA:?COMMIT_SHA is required}"

deployment_timeout="${DEPLOYMENT_TIMEOUT:-900}"
health_timeout="${HEALTH_TIMEOUT:-180}"
poll_interval=10

log() {
  printf '%s %s\n' "$(date -u '+%H:%M:%S')" "$*" >&2
}

# github_api reads one paginated collection from the REST API
github_api() {
  curl --silent --show-error --fail-with-body --max-time 30 \
    --header 'Accept: application/vnd.github+json' \
    --header "Authorization: Bearer ${GITHUB_TOKEN:?GITHUB_TOKEN is required}" \
    --header 'X-GitHub-Api-Version: 2022-11-28' \
    "https://api.github.com$1"
}

# resolve_url prints the environment URL of the newest successful deployment of COMMIT_SHA
#
# It exits 1 while no deployment has succeeded yet and 2 once one has failed for good
resolve_url() {
  local deployments statuses url state deployment_id

  deployments=$(github_api "/repos/${GITHUB_REPOSITORY}/deployments?sha=${COMMIT_SHA}&per_page=100") || return 1

  # Newest first, because a redeploy of the same commit supersedes the earlier attempt
  for deployment_id in $(jq -r 'sort_by(.created_at) | reverse | .[].id' <<<"$deployments"); do
    statuses=$(github_api "/repos/${GITHUB_REPOSITORY}/deployments/${deployment_id}/statuses?per_page=100") || return 1

    url=$(jq -r '
      [.[] | select(.state == "success") | select(.environment_url // "" != "")]
        | sort_by(.created_at) | reverse | .[0].environment_url // empty
    ' <<<"$statuses")
    if [[ -n "$url" ]]; then
      printf '%s' "$url"
      return 0
    fi

    state=$(jq -r 'sort_by(.created_at) | reverse | .[0].state // empty' <<<"$statuses")
    if [[ "$state" == "failure" || "$state" == "error" ]]; then
      log "deployment ${deployment_id} for ${COMMIT_SHA} reported state '${state}'"
      return 2
    fi
    log "deployment ${deployment_id} is in state '${state:-pending}'"
  done

  return 1
}

app_url="${APP_URL_OVERRIDE:-}"
if [[ -n "$app_url" ]]; then
  log "using the configured URL ${app_url}"
else
  log "waiting up to ${deployment_timeout}s for a Vercel deployment of ${COMMIT_SHA}"
  deadline=$(( $(date +%s) + deployment_timeout ))
  while :; do
    status=0
    app_url=$(resolve_url) || status=$?
    if (( status == 0 )); then
      break
    fi
    if (( status == 2 )); then
      log "the Vercel deployment of ${COMMIT_SHA} failed, so there is nothing to test"
      exit 1
    fi
    if (( $(date +%s) >= deadline )); then
      log "no Vercel deployment of ${COMMIT_SHA} succeeded within ${deployment_timeout}s"
      exit 1
    fi
    sleep "$poll_interval"
  done
  log "resolved ${app_url}"
fi

app_url="${app_url%/}"

# The deployment answers only once its function has started, and a cold start is not instant
curl_args=(--silent --show-error --max-time 30)
if [[ -n "${TRUSTED_OIDC_TOKEN:-}" ]]; then
  curl_args+=(--header "x-vercel-trusted-oidc-idp-token: ${TRUSTED_OIDC_TOKEN}")
fi

log "waiting up to ${health_timeout}s for ${app_url}/health to report ${COMMIT_SHA}"
body=$(mktemp)
trap 'rm -f "$body"' EXIT

deadline=$(( $(date +%s) + health_timeout ))
while :; do
  code=$(curl "${curl_args[@]}" --output "$body" --write-out '%{http_code}' "${app_url}/health" || true)

  case "$code" in
    200)
      # A protection challenge also answers 200, so the body has to be the health report itself
      reported_status=$(jq -r '.status // ""' "$body" 2>/dev/null || printf '')
      if [[ "$reported_status" != "ok" ]]; then
        log "the app answered 200 without a health report, which usually means a protection challenge"
      else
        # An empty commit means the platform did not expose one, which is not a reason to fail
        reported=$(jq -r '.commit // ""' "$body")
        if [[ -z "$reported" || "$reported" == "$COMMIT_SHA" ]]; then
          log "the app is live and reports commit '${reported:-unknown}'"
          printf 'url=%s\n' "$app_url" >>"${GITHUB_OUTPUT:?GITHUB_OUTPUT is required}"
          exit 0
        fi
        log "the app reports commit ${reported}, still waiting for ${COMMIT_SHA}"
      fi
      ;;
    30? | 401 | 403)
      # Deployment Protection turns an untrusted caller away with a redirect to SSO or a challenge
      log "the deployment answered ${code}: add this workflow as a trusted external source on the Vercel project"
      exit 1
      ;;
    *)
      log "the app answered ${code}"
      ;;
  esac

  if (( $(date +%s) >= deadline )); then
    log "the app at ${app_url} did not become healthy within ${health_timeout}s"
    cat "$body" >&2 || true
    exit 1
  fi
  sleep "$poll_interval"
done
