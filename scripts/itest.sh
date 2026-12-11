#!/bin/sh
# Run the tagged integration tests (go test -tags integration) inside the
# Debian trixie test image from docker/, as the calling user, with the
# repository mounted at /src and a private XDG_RUNTIME_DIR. Needs docker
# and, on the host, Go with this module's dependencies downloaded.
#
#   scripts/itest.sh                      # all packages
#   scripts/itest.sh -run TestX ./internal/rfb/
#   scripts/itest.sh --build ...          # rebuild the image first
#   scripts/itest.sh --build-only         # build the image and stop
#   scripts/itest.sh --shell              # a shell in the container instead
#   scripts/itest.sh --help
#
# The host's Go module cache is mounted read-only and the build cache
# read-write, and the container runs with GOPROXY=off, so it needs no
# network. AGENT_DISPLAY_TEST_IMAGE picks another image tag (`make
# integration IMAGE=...` sets it); GO names the host's go command.
set -eu

repo=$(cd "$(dirname "$0")/.." && pwd)
image=${AGENT_DISPLAY_TEST_IMAGE:-agent-display-test:trixie}
GO=${GO:-go}

usage() {
	cat <<'EOF2'
usage: scripts/itest.sh [--build | --build-only | --shell] [GO TEST ARGUMENTS]

Runs `go test -tags integration -count=1 -timeout 30m` (on ./... unless arguments are
given) in the Debian trixie test image built from docker/.

  --build       rebuild the image first
  --build-only  build the image and stop
  --shell       start a shell in the container instead of the tests
  -h, --help    show this text

Environment:
  AGENT_DISPLAY_TEST_IMAGE  image tag (default agent-display-test:trixie)
  GO                        the host's go command (default go)
EOF2
}

build=0
build_only=0
shell=0
while [ $# -gt 0 ]; do
	case $1 in
	--build) build=1; shift ;;
	--build-only) build=1; build_only=1; shift ;;
	--shell) shell=1; shift ;;
	-h | --help) usage; exit 0 ;;
	*) break ;;
	esac
done

# The image is rebuilt when docker/ changed since it was built: its
# label agent-display.docker-hash holds a hash of every file in docker/
# (the Dockerfile, the pinned Go release in docker/go-toolchain and the
# scripts). With GOTOOLCHAIN=local and no network an image with an older
# Go can't build the module, and one with an old package list tests
# against the wrong system.
want_hash=$(cd "$repo/docker" && find . -type f -print0 | LC_ALL=C sort -z | xargs -0 sha256sum | sha256sum | cut -d' ' -f1)
if [ "$build" = 0 ] && docker image inspect "$image" >/dev/null 2>&1; then
	have_hash=$(docker image inspect -f '{{index .Config.Labels "agent-display.docker-hash"}}' "$image" 2>/dev/null || true)
	if [ "$have_hash" != "$want_hash" ]; then
		echo "itest.sh: $image was built from another docker/ (hash ${have_hash:-none}); rebuilding" >&2
		build=1
	fi
else
	build=1
fi
if [ "$build" = 1 ]; then
	docker build --label "agent-display.docker-hash=$want_hash" -t "$image" "$repo/docker"
fi

[ "$build_only" = 0 ] || exit 0

modcache=$("$GO" env GOMODCACHE)
gocache=$("$GO" env GOCACHE)
mkdir -p "$gocache"

# The container cannot download modules, so every module the tests build
# with must already be in the host's cache. Listing the packages with
# the proxy off finds out here, with a clearer message than a failed
# build in the container.
if [ ! -d "$modcache/cache/download" ] ||
	! err=$(cd "$repo" && GOPROXY=off GOFLAGS=-mod=readonly "$GO" list -tags integration -deps -test ./... 2>&1 >/dev/null); then
	echo "itest.sh: the Go module cache ($modcache) lacks dependencies of this module." >&2
	echo "itest.sh: run \`$GO mod download\` in $repo, then try again." >&2
	[ -z "${err:-}" ] || printf '%s\n' "$err" | head -n 5 >&2
	exit 1
fi

# The calling user needs an entry in the container's /etc/passwd: without
# one dbus-daemon can't look up its own uid and drops every client, so
# the session's private bus is unusable. The image's file plus a line for
# that uid is mounted over it.
passwd=$(mktemp)
trap 'rm -f "$passwd"' EXIT
docker run --rm "$image" cat /etc/passwd >"$passwd"
if ! cut -d: -f3 "$passwd" | grep -qx "$(id -u)"; then
	printf '%s:x:%s:%s::/tmp/home:/bin/sh\n' "$(id -un)" "$(id -u)" "$(id -g)" >>"$passwd"
fi
chmod 0644 "$passwd"

tty=
if [ -t 0 ] && [ -t 1 ]; then
	tty=-it
fi

# The inner script makes the per-user directories a login would provide.
# It runs in the container, so its variables stay unexpanded here.
# shellcheck disable=SC2016
inner='mkdir -p "$HOME" && mkdir -p -m 0700 "$XDG_RUNTIME_DIR" && cd /src && '
if [ "$shell" = 1 ]; then
	inner="$inner"'exec bash'
else
	inner="$inner"'if [ $# -eq 0 ]; then set -- ./...; fi; exec go test -tags integration -count=1 -timeout 30m "$@"'
fi

# shellcheck disable=SC2086 # $tty is empty or one flag
docker run --rm --init $tty \
	--user "$(id -u):$(id -g)" \
	--shm-size 512m \
	-v "$passwd:/etc/passwd:ro" \
	-v "$repo:/src" \
	-v "$modcache:/gomod:ro" \
	-v "$gocache:/gocache" \
	-e GOMODCACHE=/gomod \
	-e GOCACHE=/gocache \
	-e HOME=/tmp/home \
	-e XDG_RUNTIME_DIR=/tmp/xdg-runtime \
	-e AGENT_DISPLAY_IN_CONTAINER=1 \
	"$image" sh -c "$inner" sh "$@"
