#!/bin/sh
# Builds release binaries into dist/. The version comes from the git tag, or
# from the VERSION variable.
set -eu
cd "$(dirname "$0")/.."
version=${VERSION:-$(git describe --tags --always --dirty 2>/dev/null || echo dev)}
rm -rf dist
mkdir dist
for target in linux/amd64 linux/arm64 windows/amd64 darwin/amd64 darwin/arm64; do
	export GOOS="${target%/*}" GOARCH="${target#*/}" CGO_ENABLED=0
	out="dist/chunkback-$GOOS-$GOARCH"
	[ "$GOOS" = windows ] && out="$out.exe"
	go vet ./...
	go build -trimpath -ldflags "-s -w -X main.version=$version" -o "$out" .
done
cd dist
if command -v sha256sum >/dev/null; then sha256sum chunkback-*; else shasum -a 256 chunkback-*; fi >SHA256SUMS
echo "chunkback $version"
cat SHA256SUMS
