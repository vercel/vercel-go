#!/usr/bin/env bash
#
# Empties one folder of the Vercel Blob stores the integration tests write to.
#
# Every test deletes what it created, but a run that fails, times out or is cancelled leaves objects
# behind. The workflow gives each run a folder of its own and runs this at the end of the run, even a
# failed one, so nothing accumulates in the stores and concurrent runs never touch each other's data.
#
# Inputs, all through the environment:
#   BLOB_TEST_PREFIX               folder to empty, which must name something below the test root
#   BLOB_PUBLIC_READ_WRITE_TOKEN   read-write token for the public store, optional
#   BLOB_PRIVATE_READ_WRITE_TOKEN  read-write token for the private store, optional
#   BLOB_API_URL                   control-plane URL, defaults to the Vercel endpoint
#
# At least one token has to be set. Passing the test root itself empties every run's folder, so only
# do that deliberately and never while another run is in flight.

set -euo pipefail

# integration_root is the only folder this script is ever allowed to delete inside
readonly integration_root='vercelblob-go-integration/'
readonly api_version='12'
readonly list_page_size=1000
readonly delete_batch_size=100
readonly maximum_pages=100

log() {
  printf '%s %s\n' "$(date -u '+%H:%M:%S')" "$*" >&2
}

die() {
  log "$*"
  exit 1
}

api_url="${BLOB_API_URL:-https://vercel.com/api/blob}"
api_url="${api_url%/}"

# A prefix that reaches outside the test root could empty unrelated parts of a store
prefix="${BLOB_TEST_PREFIX:-}"
[[ -n "$prefix" ]] || die "BLOB_TEST_PREFIX is required"
[[ "$prefix" == */ ]] || prefix="${prefix}/"
[[ "$prefix" != *//* ]] || die "BLOB_TEST_PREFIX cannot contain '//'"
[[ "$prefix" == "${integration_root}"* ]] || die "BLOB_TEST_PREFIX must start with '${integration_root}'"

# blob_api calls the Blob control plane with the credentials of one store
blob_api() {
  local token="$1"
  shift

  curl --silent --show-error --fail-with-body --max-time 60 \
    --header "Authorization: Bearer ${token}" \
    --header "X-Api-Version: ${api_version}" \
    --header 'User-Agent: vercelblob-go-ci-cleanup' \
    "$@"
}

urls_file=$(mktemp)
payload_file=$(mktemp)
trap 'rm -f "$urls_file" "$payload_file"' EXIT

# empty_store removes every object under the prefix from one store
empty_store() {
  local name="$1" token="$2"
  local page response cursor total index batch

  # Collect the whole listing first, because deleting objects invalidates a listing cursor
  : >"$urls_file"
  cursor=''
  for (( page = 0; page < maximum_pages; page++ )); do
    local args=(--get --data-urlencode "prefix=${prefix}" --data-urlencode "limit=${list_page_size}")
    if [[ -n "$cursor" ]]; then
      args+=(--data-urlencode "cursor=${cursor}")
    fi

    response=$(blob_api "$token" "${args[@]}" "$api_url") || die "${name} store: listing ${prefix} failed"
    jq -r '.blobs[]?.url' <<<"$response" >>"$urls_file"

    [[ "$(jq -r '.hasMore // false' <<<"$response")" == 'true' ]] || break
    cursor=$(jq -r '.cursor // ""' <<<"$response")
    [[ -n "$cursor" ]] || break
  done

  local urls=()
  mapfile -t urls <"$urls_file"
  total=${#urls[@]}
  if (( total == 0 )); then
    log "${name} store: nothing left under ${prefix}"
    return 0
  fi

  # One request per batch keeps each payload well inside the service limit
  for (( index = 0; index < total; index += delete_batch_size )); do
    batch=("${urls[@]:index:delete_batch_size}")
    printf '%s\n' "${batch[@]}" | jq -Rs 'split("\n") | map(select(length > 0)) | {urls: .}' >"$payload_file"

    blob_api "$token" \
      --request POST \
      --header 'Content-Type: application/json' \
      --data @"$payload_file" \
      "${api_url}/delete" >/dev/null || die "${name} store: deleting ${#batch[@]} object(s) failed"
  done

  log "${name} store: removed ${total} object(s) under ${prefix}"
}

stores=0
if [[ -n "${BLOB_PUBLIC_READ_WRITE_TOKEN:-}" ]]; then
  empty_store 'public' "$BLOB_PUBLIC_READ_WRITE_TOKEN"
  stores=$(( stores + 1 ))
fi
if [[ -n "${BLOB_PRIVATE_READ_WRITE_TOKEN:-}" ]]; then
  empty_store 'private' "$BLOB_PRIVATE_READ_WRITE_TOKEN"
  stores=$(( stores + 1 ))
fi

(( stores > 0 )) || die 'set BLOB_PUBLIC_READ_WRITE_TOKEN, BLOB_PRIVATE_READ_WRITE_TOKEN, or both'
