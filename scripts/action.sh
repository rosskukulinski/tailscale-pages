#!/usr/bin/env bash
# Entry point for the Tailscale Pages GitHub Action (see action.yml).
# Speaks the control-plane HTTP API directly so the runner needs only
# tar, curl and jq, with no Go toolchain or release binary.
set -euo pipefail

die() { echo "::error::$*"; exit 1; }

server="${INPUT_SERVER%/}"
[[ $server == https://* || $server == http://* ]] || die "server must be a URL like https://pages.<tailnet>.ts.net (got '$server')"

# --- site name -------------------------------------------------------------
site="${INPUT_SITE:-${GITHUB_REPOSITORY#*/}}"
site="$(printf '%s' "$site" | tr '[:upper:]_.' '[:lower:]--')"

pr=""
case "${INPUT_PREVIEW:-auto}" in
  true) pr="$(jq -r '.pull_request.number // empty' "$GITHUB_EVENT_PATH")"
        [[ -n $pr ]] || die "preview: true needs a pull_request event" ;;
  auto) [[ ${GITHUB_EVENT_NAME:-} == pull_request* ]] &&
          pr="$(jq -r '.pull_request.number // empty' "$GITHUB_EVENT_PATH")" ;;
  false) ;;
  *) die "preview must be auto, true or false" ;;
esac

if [[ -n $pr ]]; then
  suffix="-pr-$pr"
  base="${site:0:$((63 - ${#suffix}))}"
  site="${base%%-}$suffix"
fi
[[ $site =~ ^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$ ]] || die "invalid site name '$site' (lowercase letters, digits, hyphens; max 63)"
echo "site=$site" >>"$GITHUB_OUTPUT"

# --- source metadata ---------------------------------------------------------
commit="${GITHUB_SHA:-}"
ref="${GITHUB_REF:-}"
if [[ -n $pr ]]; then
  # GITHUB_SHA is a synthetic merge commit on PRs; record the PR head instead.
  commit="$(jq -r '.pull_request.head.sha // empty' "$GITHUB_EVENT_PATH")"
  ref="$(jq -r '.pull_request.head.ref // empty' "$GITHUB_EVENT_PATH")"
fi
repo_url="${GITHUB_SERVER_URL:-https://github.com}/${GITHUB_REPOSITORY:-}"
run_url="$repo_url/actions/runs/${GITHUB_RUN_ID:-}"

# --- wait for the tailnet ---------------------------------------------------
# A freshly joined runner can take a few seconds to resolve MagicDNS names.
curl -sS -o /dev/null --max-time 10 --retry 10 --retry-delay 3 --retry-all-errors \
  "$server/api/sites" || die "cannot reach $server: is this runner on the tailnet?"

resp="$(mktemp)"
trap 'rm -f "$resp"' EXIT
api_error() { jq -r '.error // empty' "$resp" 2>/dev/null || true; }

# --- GitHub deployments ------------------------------------------------------
# Once a preview is gone, mark the PR's deployments in the environment
# inactive so GitHub stops linking to a dead hostname. For pull_request
# events GitHub records environment deployments against the head branch.
# Failures only warn: the site itself is already deleted.
deactivate_deployments() {
  local env="${INPUT_ENVIRONMENT:-preview}" token="${INPUT_GITHUB_TOKEN:-}"
  local api="${GITHUB_API_URL:-https://api.github.com}/repos/${GITHUB_REPOSITORY:-}/deployments"
  if [[ -z $token ]]; then
    echo "::warning::no github-token; not marking $env deployments for $ref inactive"
    return 0
  fi
  local hdr=(-H "Authorization: Bearer $token" -H 'Accept: application/vnd.github+json' -H 'X-GitHub-Api-Version: 2022-11-28')
  local query ids id code
  query="$(jq -rn --arg env "$env" --arg ref "$ref" '"environment=\($env|@uri)&ref=\($ref|@uri)&per_page=100"')"
  code="$(curl -sS -o "$resp" -w '%{http_code}' "${hdr[@]}" "$api?$query")" || code=000
  if [[ $code != 2* ]] || ! ids="$(jq -r '.[].id' "$resp" 2>/dev/null)"; then
    echo "::warning::could not list $env deployments for $ref (HTTP $code); is deployments: write granted?"
    return 0
  fi
  for id in $ids; do
    code="$(curl -sS -o "$resp" -w '%{http_code}' -X POST "${hdr[@]}" \
      -d '{"state":"inactive"}' "$api/$id/statuses")" || code=000
    if [[ $code == 2* ]]; then
      echo "Marked deployment $id ($env, $ref) inactive"
    else
      echo "::warning::could not mark deployment $id inactive (HTTP $code)"
    fi
  done
}

case "${INPUT_COMMAND:-deploy}" in
deploy)
  [[ -d $INPUT_PATH ]] || die "path '$INPUT_PATH' is not a directory (did the build step run?)"
  [[ -f $INPUT_PATH/index.html ]] || die "'$INPUT_PATH/index.html' not found; path must be the built site root"

  echo "Deploying $INPUT_PATH to $site via $server"
  code="$(tar -C "$INPUT_PATH" --exclude=.git -czf - . |
    curl -sS -o "$resp" -w '%{http_code}' -X POST -T - \
      -H 'Content-Type: application/gzip' \
      -H "X-Tspages-Source-Url: $repo_url" \
      -H "X-Tspages-Commit: $commit" \
      -H "X-Tspages-Ref: $ref" \
      -H "X-Tspages-Run-Url: $run_url" \
      "$server/api/sites/$site/deploy")"
  [[ $code == 2* ]] || die "deploy failed (HTTP $code): $(api_error)"

  url="$(jq -r '.url // empty' "$resp")"
  deployment="$(jq -r '.deployment' "$resp")"
  warning="$(jq -r '.warning // empty' "$resp")"
  [[ -z $warning ]] || echo "::warning::$warning"
  {
    echo "page_url=$url"
    echo "deployment=$deployment"
  } >>"$GITHUB_OUTPUT"
  {
    echo "### Tailscale Pages"
    echo
    echo "| Site | URL | Deployment |"
    echo "|---|---|---|"
    echo "| \`$site\` | ${url:-_starting_} | \`$deployment\` |"
    echo
    echo "_Reachable only from devices on the tailnet._"
  } >>"$GITHUB_STEP_SUMMARY"
  echo "Deployed ${url:-$site} ($deployment)"
  ;;

delete)
  code="$(curl -sS -o "$resp" -w '%{http_code}' -X DELETE "$server/api/sites/$site")"
  case "$code" in
    204) echo "Deleted $site" ;;
    404) echo "::notice::$site does not exist; nothing to delete" ;;
    *) die "delete failed (HTTP $code): $(api_error)" ;;
  esac
  [[ -z $pr ]] || deactivate_deployments
  ;;

*) die "command must be deploy or delete" ;;
esac
