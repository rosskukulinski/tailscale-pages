#!/bin/sh
# tracking-issue.sh <label> <title> found|clean <body-file>: keep one open
# issue per scheduled check, found by label and title (the tailworks
# v8-check / fuzz-issue pattern). found: comment on the open issue, or open
# one with <label>. clean: close the open issue, if any, so the next finding
# opens a fresh one. Needs gh with GH_TOKEN and GH_REPO; RUN_URL names the
# run. TRACKING_ISSUE_DRY=1 prints what it would do.
set -eu
[ $# -eq 4 ] || { echo "usage: tracking-issue.sh <label> <title> found|clean <body-file>" >&2; exit 2; }
label=$1 title=$2 result=$3 body=$4
dry=${TRACKING_ISSUE_DRY:-}
run() { if [ -n "$dry" ]; then echo "dry: $*"; else "$@"; fi; }

# Labels this script files with; created if the repo doesn't have them yet,
# because `gh issue create --label` fails on an unknown label.
case $label in
security) desc="Security hardening or a security finding" color=B60205 ;;
flaky-test) desc="Test fails intermittently; not caused by the PR it failed on" color=FBCA04 ;;
*) desc="" color=EDEDED ;;
esac

n=""
[ -n "$dry" ] || n=$(gh issue list --state open --label "$label" --search "\"$title\" in:title" --json number --jq '.[0].number // empty')

case $result in
clean)
	if [ -n "$n" ]; then
		run gh issue close "$n" --comment "Clean again on $(date -u +%Y-%m-%d) at ${GITHUB_SHA:-HEAD}: ${RUN_URL:-}"
	else
		echo "tracking-issue: $title: clean, nothing open"
	fi ;;
found)
	echo "::warning::$title: ${RUN_URL:-}"
	if [ -n "$n" ]; then
		run gh issue comment "$n" --body-file "$body"
	else
		run gh label create "$label" --description "$desc" --color "$color" 2>/dev/null || true
		printf '\nOpened by .github/workflows/scheduled.yml. The next clean run closes it.\n' >>"$body"
		run gh issue create --title "$title" --label "$label" --body-file "$body"
	fi ;;
*) echo "tracking-issue: result must be found or clean, not $result" >&2; exit 2 ;;
esac
