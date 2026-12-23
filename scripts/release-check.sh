#!/bin/sh
# release-check.sh <tag>: is this checkout ready to be tagged and released
# as <tag>? Run it on the commit you are about to tag (`make release-check
# TAG=v0.2.0`); release.yml runs it on the pushed tag before anything else,
# so a bad tag fails in seconds, not after the builds. Adapted from
# tailworks' scripts/release-check.sh.
#
# Checks:
#   - <tag> is vMAJOR.MINOR.PATCH (optionally -prerelease);
#   - it is newer than every existing v* tag (other than itself);
#   - HEAD is on origin/main;
#   - the working tree is clean (so the build is the tagged commit);
#   - go.mod has no replace directive (a release must build from the proxy).
#
# It prints every problem, then exits 1 if there was one.
set -eu
if [ $# -ne 1 ] || [ -z "$1" ]; then
	echo "usage: release-check.sh <tag>  (make release-check TAG=vX.Y.Z)" >&2
	exit 2
fi
TAG=$1
cd "$(git rev-parse --show-toplevel)"

fail=0
bad() { printf 'release-check: %s\n' "$*" >&2; fail=1; }

printf '%s\n' "$TAG" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$' ||
	{ echo "release-check: tag $TAG is not vMAJOR.MINOR.PATCH[-pre]" >&2; exit 2; }

newest=$(git tag --list 'v*.*.*' | grep -vx "$TAG" | sed 's/^v//' | sort -t. -k1,1n -k2,2n -k3,3n | tail -n 1)
if [ -n "$newest" ]; then
	top=$(printf '%s\n%s\n' "$newest" "${TAG#v}" | sort -t. -k1,1n -k2,2n -k3,3n | tail -n 1)
	if [ "$top" != "${TAG#v}" ] || [ "$newest" = "${TAG#v}" ]; then
		bad "$TAG is not newer than v$newest"
	fi
fi

git fetch -q origin main 2>/dev/null || bad "could not fetch origin/main"
git merge-base --is-ancestor HEAD origin/main 2>/dev/null || bad "HEAD ($(git rev-parse --short HEAD)) is not on origin/main: merge first, then tag main"

[ -z "$(git status --porcelain)" ] || bad "the working tree has uncommitted changes"

! grep -Eq '^[[:space:]]*replace[[:space:]]' go.mod || bad "go.mod has a replace directive"

[ $fail = 0 ] || exit 1
echo "release-check: $TAG is ready to tag"
