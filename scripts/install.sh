#!/bin/sh
# install.sh: download the tspages CLI from GitHub Releases, check it
# against the release's checksums.txt, and put it on your PATH.
#
#   curl -fsSL https://github.com/rosskukulinski/tspages/releases/latest/download/install.sh | sh
#
# Environment:
#   TSPAGES_VERSION      release to install, e.g. v0.2.0 (default: latest)
#   TSPAGES_INSTALL_DIR  where to put tspages (default: /usr/local/bin if
#                        writable, else ~/.local/bin)
#   TSPAGES_RELEASES     releases URL (default: this repo's; tests override it)
#
# Linux and macOS, amd64 and arm64. Needs curl, tar and sha256sum or shasum.
# release.yml attaches this script to every release.
set -eu

RELEASES=${TSPAGES_RELEASES:-https://github.com/rosskukulinski/tspages/releases}
VERSION=${TSPAGES_VERSION:-}

die() { echo "install.sh: $*" >&2; exit 1; }
for bin in curl tar uname; do
	command -v "$bin" >/dev/null || die "$bin is required"
done
if command -v sha256sum >/dev/null; then
	sha256() { sha256sum "$1" | cut -d' ' -f1; }
elif command -v shasum >/dev/null; then
	sha256() { shasum -a 256 "$1" | cut -d' ' -f1; }
else
	die "sha256sum or shasum is required"
fi

case $(uname -s) in
Linux) os=linux ;;
Darwin) os=darwin ;;
*) die "unsupported OS $(uname -s); build from source: go install github.com/rosskukulinski/tspages/cmd/tspages@latest" ;;
esac
case $(uname -m) in
x86_64 | amd64) arch=amd64 ;;
aarch64 | arm64) arch=arm64 ;;
*) die "unsupported architecture $(uname -m)" ;;
esac

if [ -z "$VERSION" ]; then
	# /releases/latest redirects to /releases/tag/<tag>.
	url=$(curl -fsSLI -o /dev/null -w '%{url_effective}' "$RELEASES/latest") || die "could not look up the latest release"
	VERSION=${url##*/}
fi
case $VERSION in
v[0-9]*) ;;
[0-9]*) VERSION=v$VERSION ;;
*) die "could not tell the version from '$VERSION'" ;;
esac

name="tspages_${VERSION#v}_${os}_${arch}"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

echo "install.sh: downloading tspages $VERSION ($os/$arch)"
curl -fsSL -o "$tmp/$name.tar.gz" "$RELEASES/download/$VERSION/$name.tar.gz" || die "download failed: $RELEASES/download/$VERSION/$name.tar.gz"
curl -fsSL -o "$tmp/checksums.txt" "$RELEASES/download/$VERSION/checksums.txt" || die "download failed: checksums.txt"

want=$(awk -v f="$name.tar.gz" '{ sub(/^\*/, "", $2); sub(/^\.\//, "", $2) } $2 == f { print $1 }' "$tmp/checksums.txt")
[ -n "$want" ] || die "$name.tar.gz is not in checksums.txt"
got=$(sha256 "$tmp/$name.tar.gz")
[ "$got" = "$want" ] || die "checksum mismatch for $name.tar.gz: got $got, want $want"

tar -C "$tmp" -xzf "$tmp/$name.tar.gz"
[ -f "$tmp/$name/tspages" ] || die "$name.tar.gz has no tspages binary"

dir=${TSPAGES_INSTALL_DIR:-}
if [ -z "$dir" ]; then
	if [ -d /usr/local/bin ] && [ -w /usr/local/bin ]; then dir=/usr/local/bin; else dir=$HOME/.local/bin; fi
fi
mkdir -p "$dir"
# Install via a temp name and rename, so a running tspages is never half-written.
cp "$tmp/$name/tspages" "$dir/.tspages.new"
chmod 755 "$dir/.tspages.new"
mv -f "$dir/.tspages.new" "$dir/tspages"

echo "install.sh: installed $("$dir/tspages" version) to $dir/tspages"
case ":$PATH:" in
*":$dir:"*) ;;
*) echo "install.sh: $dir is not on your PATH; add it, e.g. export PATH=\"$dir:\$PATH\"" ;;
esac
