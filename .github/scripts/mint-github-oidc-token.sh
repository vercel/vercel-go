#!/usr/bin/env bash
#
# Mints the OIDC token GitHub issues to this workflow run and publishes it as a step output.
#
# The deployed test app verifies this token instead of trusting anyone who can reach its URL, so the
# job needs id-token: write for the request endpoint below to be available at all.
#
# Inputs, all through the environment:
#   ACTIONS_ID_TOKEN_REQUEST_URL    set by the runner when the job has id-token: write
#   ACTIONS_ID_TOKEN_REQUEST_TOKEN  set by the runner alongside the URL
#   OIDC_AUDIENCE                   audience to request, which the app checks
#   GITHUB_OUTPUT                   step output file that receives "token"

set -euo pipefail

: "${ACTIONS_ID_TOKEN_REQUEST_URL:?the job needs id-token: write permission}"
: "${ACTIONS_ID_TOKEN_REQUEST_TOKEN:?the job needs id-token: write permission}"
: "${OIDC_AUDIENCE:?OIDC_AUDIENCE is required}"
: "${GITHUB_OUTPUT:?GITHUB_OUTPUT is required}"

audience=$(jq -rn --arg audience "$OIDC_AUDIENCE" '$audience|@uri')

# The request URL already carries a query string, so the audience is appended to it
response=$(curl --silent --show-error --fail-with-body --max-time 30 \
  --header "Authorization: bearer ${ACTIONS_ID_TOKEN_REQUEST_TOKEN}" \
  --header 'Accept: application/json; api-version=2.0' \
  "${ACTIONS_ID_TOKEN_REQUEST_URL}&audience=${audience}")

token=$(jq -r '.value // empty' <<<"$response")
if [[ -z "$token" ]]; then
  echo "the token endpoint returned no token" >&2
  exit 1
fi

# Mask before publishing, so the token cannot reach the log through a later step
echo "::add-mask::${token}"
printf 'token=%s\n' "$token" >>"$GITHUB_OUTPUT"

echo "minted a GitHub OIDC token for audience ${OIDC_AUDIENCE}" >&2
