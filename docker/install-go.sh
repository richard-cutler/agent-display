#!/bin/sh
# install-go.sh PREFIX: install the Go release named in go-toolchain (next
# to this script) from the official tarball into PREFIX/go, checked
# against the pinned checksum, and link go and gofmt into PREFIX/bin.
# The test image (docker/Dockerfile) and scripts/ci.sh setup use it.
set -eu

here=$(cd "$(dirname "$0")" && pwd)
prefix=${1:?usage: install-go.sh PREFIX}
# shellcheck disable=SC1091 # go-toolchain holds only VAR=value lines
. "$here/go-toolchain"

case $(uname -m) in
x86_64) arch=amd64 ;;
aarch64) arch=arm64 ;;
*) echo "install-go.sh: no Go build for $(uname -m)" >&2; exit 1 ;;
esac
eval "want=\${GO_SHA256_$arch:-}"
[ -n "$want" ] || { echo "install-go.sh: no checksum for $arch in go-toolchain" >&2; exit 1; }

tarball=go$GO_VERSION.linux-$arch.tar.gz
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
curl -fsSL -o "$tmp/$tarball" "https://go.dev/dl/$tarball"
got=$(sha256sum "$tmp/$tarball" | cut -d' ' -f1)
if [ "$got" != "$want" ]; then
	echo "install-go.sh: $tarball: checksum mismatch (got $got, want $want)" >&2
	exit 1
fi
rm -rf "$prefix/go"
mkdir -p "$prefix/bin"
tar -xzf "$tmp/$tarball" -C "$prefix"
ln -sf "$prefix/go/bin/go" "$prefix/bin/go"
ln -sf "$prefix/go/bin/gofmt" "$prefix/bin/gofmt"
"$prefix/bin/go" version
