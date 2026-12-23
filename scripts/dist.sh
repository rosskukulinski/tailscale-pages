#!/bin/sh
# dist.sh <version> [os/arch…]: release tarballs and checksums in dist/.
#
#   dist/tspages_<version>_<os>_<arch>.tar.gz   (tspages, README.md, LICENSE)
#   dist/checksums.txt
#   dist/install.sh                             (scripts/install.sh, as a release asset)
#
# release.yml runs this; `make dist VERSION=v0.2.0` runs it locally.
# Every binary is static (CGO_ENABLED=0). The one this host can run is
# smoke-tested: `tspages version` must print <version>.
set -eu
[ $# -ge 1 ] || { echo "usage: dist.sh <version> [os/arch…]" >&2; exit 2; }
VERSION=$1
shift
TARGETS=${*:-linux/amd64 linux/arm64 darwin/amd64 darwin/arm64}
cd "$(git rev-parse --show-toplevel)"
rm -rf dist
mkdir dist
sha256() { if command -v sha256sum >/dev/null; then sha256sum "$@"; else shasum -a 256 "$@"; fi; }
host="$(go env GOHOSTOS)/$(go env GOHOSTARCH)"

for target in $TARGETS; do
	os=${target%/*} arch=${target#*/}
	name="tspages_${VERSION#v}_${os}_${arch}"
	mkdir "dist/$name"
	CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath \
		-ldflags "-s -w -X main.version=$VERSION" -o "dist/$name/tspages" ./cmd/tspages
	cp README.md LICENSE "dist/$name/"
	if [ "$target" = "$host" ]; then
		got=$("dist/$name/tspages" version)
		[ "$got" = "tspages $VERSION" ] || { echo "dist: $name prints '$got', want 'tspages $VERSION'" >&2; exit 1; }
		echo "dist: $name: smoke test ok ($got)"
	fi
	COPYFILE_DISABLE=1 tar -C dist -czf "dist/$name.tar.gz" "$name"
	rm -r "dist/${name:?}"
done
(cd dist && sha256 ./*.tar.gz >checksums.txt && cat checksums.txt)
cp scripts/install.sh dist/install.sh
