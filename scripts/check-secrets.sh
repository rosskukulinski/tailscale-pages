#!/bin/sh
# Fail if any tracked or staged file contains something shaped like a
# credential (a Tailscale key, a private key, a GitHub, AWS, npm or Slack
# token) or a real person's home directory. Run by `make lint`.
# Adapted from tailworks' scripts/check-secrets.sh.
#
# Patterns that must never be published but can't be listed here either
# (a personal tailnet name, a private hostname): one extended regex per line
# in .git/info/private-patterns, which is never committed.
cd "$(git rev-parse --show-toplevel)" || exit 1
fail=0
excl=':!scripts/check-secrets.sh :!scripts/pre-commit'

# secret <what> <regex> [<allowed regex>]: flag tracked files with a line
# matching <regex>, minus lines matching <allowed regex>. Prints file:line
# only, never the match itself.
secret() {
  # shellcheck disable=SC2086 # excl is a list of pathspecs
  hits=$(git grep -n -E -e "$2" -- . $excl 2>/dev/null | { if [ -n "${3:-}" ]; then grep -vE "$3"; else cat; fi; } | cut -d: -f1,2)
  if [ -n "$hits" ]; then
    echo "check-secrets: a tracked file contains $1:" >&2
    printf '%s\n' "$hits" | sed 's/^/  /' >&2
    fail=1
  fi
}
secret 'a Tailscale key' 'tskey-(auth|client|api)-[A-Za-z0-9]{8,}-[A-Za-z0-9]{20,}'
secret 'a private key (PEM header)' '-----BEGIN [A-Z ]*PRIVATE KEY-----'
secret 'a GitHub token' 'gh[opsur]_[A-Za-z0-9]{36}|github_pat_[A-Za-z0-9_]{20,}'
secret 'an AWS access key ID' 'AKIA[0-9A-Z]{16}' 'AKIA[0-9A-Z]{9}EXAMPLE'
secret 'an npm token' 'npm_[A-Za-z0-9]{36}'
secret 'a Slack token' 'xox[baprs]-[A-Za-z0-9-]+'

# Home directories: only placeholder users are allowed in examples.
home_ok='^/(Users|home)/(me|you|user|USER|runner|nonroot|example)$'
# shellcheck disable=SC2086
bad_homes=$(git grep -h -oE '/(Users|home)/[A-Za-z0-9_.-]+' -- . $excl 2>/dev/null |
  sort -u | grep -vE "$home_ok")
if [ -n "$bad_homes" ]; then
  echo "check-secrets: a tracked file names a real home directory (use /Users/me or ~):" >&2
  for h in $bad_homes; do
    # shellcheck disable=SC2086
    git grep -n -F "$h" -- . $excl | cut -d: -f1,2 | sed 's/^/  /' >&2
  done
  fail=1
fi

extra="$(git rev-parse --git-common-dir)/info/private-patterns"
if [ -f "$extra" ] && grep -qvE '^[[:space:]]*(#|$)' "$extra"; then
  pats=$(mktemp) || exit 1
  grep -vE '^[[:space:]]*(#|$)' "$extra" >"$pats"
  hits=$(git grep -n -iE -f "$pats" -- . | cut -d: -f1,2)
  if [ -n "$hits" ]; then
    echo "check-secrets: a tracked file matches $extra:" >&2
    printf '%s\n' "$hits" | sed 's/^/  /' >&2
    fail=1
  fi
  rm -f "$pats"
fi

[ "$fail" = 0 ] || exit 1
echo "check-secrets: ok"
