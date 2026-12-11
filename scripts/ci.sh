#!/bin/sh
# The CI steps, run by .github/workflows/ci.yml in a debian:trixie job
# container as root.
#
# WARNING: `setup` is for throwaway root containers only. It installs
# system packages and files under /usr, adds a user, and gives the whole
# checkout to that user. It refuses to run outside a container.
#
#   scripts/ci.sh packages      print the Debian packages of docker/packages.txt
#   scripts/ci.sh setup         install those packages, gcc, Go, Node and pnpm, and
#                               the unprivileged user the tests run as
#   scripts/ci.sh as-user CMD   run CMD as that user with a private XDG_RUNTIME_DIR
#   scripts/ci.sh test [GROUP...]
#                               the test groups (as the user), all of them when none
#                               is named. CI runs each as a job of its own:
#                                 lint         check, gofmt, vet, the frontend's linter,
#                                              darwin vet
#                                 unit         the unit tests
#                                 race         the unit tests with the race detector
#                                 integration  frontend build, integration tests
#                                 e2e          Playwright on the mock dashboard
#                                 e2e-real     Playwright on a real dashboard
#                                 build        cross builds, a build with the oldest
#                                              Go that go.mod allows
#                               vulncheck is a job of its own too
#   scripts/ci.sh check         shellcheck the scripts; check that go.mod's toolchain
#                               line names the Go release docker/go-toolchain pins and
#                               that docker/packages.txt lists packages
#   scripts/ci.sh vulncheck     govulncheck in binary mode on the binaries in dist/
#                               (fails on any finding; needs network for the database)
#   scripts/ci.sh install-node PREFIX
#   scripts/ci.sh install-pnpm DIR
#                               the pinned, checksum-verified downloads setup uses
#                               (Go comes from docker/install-go.sh, which the test
#                               image uses too)
#
# `packages`, `check` and `vulncheck` work on any machine (`make check`,
# `make vulncheck`); `test` expects the system that `setup` makes.
#
# Environment: NODE_VERSION, PNPM_VERSION and GOVULNCHECK_VERSION pin the
# downloads; CI_USER names the unprivileged user (default ci); GO names
# the go command for check and vulncheck; CI_SETUP_ANYWHERE=1 lets setup
# run as root outside a container.
set -eu

repo=$(cd "$(dirname "$0")/.." && pwd)
NODE_VERSION=${NODE_VERSION:-22.23.5}
PNPM_VERSION=${PNPM_VERSION:-12.6.0}
# govulncheck is installed with `go install`, which checks the module
# against the Go checksum database.
GOVULNCHECK_VERSION=${GOVULNCHECK_VERSION:-v1.10.0}
CI_USER=${CI_USER:-ci}
GO=${GO:-go}
export PLAYWRIGHT_BROWSERS_PATH="${PLAYWRIGHT_BROWSERS_PATH:-/opt/ms-playwright}"

die() {
	echo "ci.sh: $*" >&2
	exit 1
}

usage() {
	cat <<'EOF2'
usage: scripts/ci.sh COMMAND

  packages            print the Debian packages of docker/packages.txt
  setup               THROWAWAY ROOT CONTAINERS ONLY: install the packages, gcc, Go,
                      Node and pnpm system-wide, add the user the tests run as and
                      give the checkout to that user
  as-user CMD...      run CMD as that user
  test [GROUP...]     the test groups CI runs, on the system that setup makes:
                      lint, unit, race, integration, e2e, e2e-real, build
                      (all of them when none is named)
  check               shellcheck the scripts; compare go.mod with docker/go-toolchain
  vulncheck           govulncheck on the binaries in dist/
  install-node PREFIX unpack the pinned Node release into PREFIX
  install-pnpm DIR    install the pinned pnpm binary into DIR
EOF2
}

# The package names in docker/packages.txt, which the Dockerfile installs
# too. An empty list is an error: it would leave a test system without
# the programs under test.
packages() {
	list=$(sed 's/#.*//' "$repo/docker/packages.txt" | tr -s '[:space:]' '\n' | grep . | sort -u) || true
	[ -n "$list" ] || die "docker/packages.txt lists no packages"
	bad=$(printf '%s\n' "$list" | grep -vE '^[a-z0-9][a-z0-9.+-]*$') || true
	[ -z "$bad" ] || die "docker/packages.txt: not a package name: $(echo "$bad" | head -n1)"
	printf '%s\n' "$list"
}

# The Node and pnpm downloads are pinned and checked against the
# checksums their publishers list next to them.
arch() {
	case $(uname -m) in
	x86_64) echo x64 ;;
	aarch64) echo arm64 ;;
	*) die "no Node or pnpm build for $(uname -m)" ;;
	esac
}

# install_node PREFIX: the official Node tarball, unpacked into PREFIX.
install_node() {
	tarball=node-v$NODE_VERSION-linux-$(arch).tar.xz
	base=https://nodejs.org/dist/v$NODE_VERSION
	tmp=$(mktemp -d)
	curl -fsSL -o "$tmp/$tarball" "$base/$tarball"
	curl -fsSL -o "$tmp/SHASUMS256.txt" "$base/SHASUMS256.txt"
	(cd "$tmp" && grep " $tarball\$" SHASUMS256.txt | sha256sum -c -) || die "$tarball: checksum mismatch"
	mkdir -p "$1"
	tar -xJf "$tmp/$tarball" -C "$1" --strip-components=1
	rm -rf "$tmp"
}

# install_pnpm DIR: pnpm's own native binary (the @pnpm/exe.linux-*
# package from the registry, which the pnpm package itself installs),
# checked against the registry's sha512 integrity, without npm.
install_pnpm() {
	pkg=@pnpm/exe.linux-$(arch)
	meta=$(curl -fsSL "https://registry.npmjs.org/$pkg/$PNPM_VERSION")
	url=$(printf '%s' "$meta" | jq -r .dist.tarball)
	want=$(printf '%s' "$meta" | jq -r .dist.integrity | sed 's/^sha512-//' | base64 -d | od -An -v -tx1 | tr -d ' \n')
	tmp=$(mktemp -d)
	curl -fsSL -o "$tmp/pnpm.tgz" "$url"
	got=$(sha512sum "$tmp/pnpm.tgz" | cut -d' ' -f1)
	if [ -z "$want" ] || [ "$got" != "$want" ]; then
		die "$url: checksum mismatch"
	fi
	tar -xzf "$tmp/pnpm.tgz" -C "$tmp" package/pnpm
	mkdir -p "$1"
	install -m 0755 "$tmp/package/pnpm" "$1/pnpm"
	rm -rf "$tmp"
}

# Whether this is a docker or podman container.
in_container() {
	[ -e /.dockerenv ] || [ -e /run/.containerenv ]
}

setup() {
	[ "$(id -u)" = 0 ] || die "setup runs as root, in a throwaway container"
	if ! in_container && [ "${CI_SETUP_ANYWHERE:-}" != 1 ]; then
		die "setup changes the system and the ownership of the checkout, and this is not a container; set CI_SETUP_ANYWHERE=1 to run it anyway"
	fi
	pkgs=$(packages)
	export DEBIAN_FRONTEND=noninteractive
	apt-get update
	# shellcheck disable=SC2086 # one word per package
	apt-get install -y --no-install-recommends $pkgs \
		ca-certificates curl xz-utils jq gcc libc6-dev shellcheck
	mkdir -p /tmp/.X11-unix && chmod 1777 /tmp/.X11-unix
	# The fake host service the Dockerfile installs too.
	install -D -m 0644 "$repo/docker/fake-hostsvc/io.github.richard_cutler.AgentDisplayFakeHostService.service" \
		/usr/share/dbus-1/services/io.github.richard_cutler.AgentDisplayFakeHostService.service
	install -D -m 0755 "$repo/docker/fake-hostsvc/agent-display-fake-hostsvc" /usr/local/bin/agent-display-fake-hostsvc

	"$repo/docker/install-go.sh" /usr/local
	install_node /usr/local
	install_pnpm /usr/local/bin
	node --version
	pnpm --version

	id "$CI_USER" >/dev/null 2>&1 || useradd -m -s /bin/sh "$CI_USER"
	chown -R "$CI_USER:$CI_USER" "$repo"
	mkdir -p "$PLAYWRIGHT_BROWSERS_PATH"
	chown "$CI_USER:$CI_USER" "$PLAYWRIGHT_BROWSERS_PATH"
}

# Run "$@" as the CI user, the way scripts/itest.sh runs the tests: not
# root, with its own HOME and a 0700 XDG_RUNTIME_DIR.
as_user() {
	[ "$(id -u)" = 0 ] || exec "$@"
	home=$(getent passwd "$CI_USER" | cut -d: -f6)
	uid=$(id -u "$CI_USER")
	rt=/tmp/xdg-runtime-$uid
	install -d -m 0700 -o "$CI_USER" -g "$CI_USER" "$rt"
	# AGENT_DISPLAY_IN_CONTAINER=1 makes the environment test fail, not
	# skip, when one of its GTK, Qt or Chromium apps is missing, as under
	# scripts/itest.sh: setup installs them all. The pnpm store goes to
	# the user's home, not the workspace. The GIT_CONFIG variables mark
	# the checkout as a safe.directory for this user, so the Makefile's
	# git commands work whoever owns the files.
	exec setpriv --reuid="$CI_USER" --regid="$CI_USER" --init-groups \
		env HOME="$home" USER="$CI_USER" XDG_RUNTIME_DIR="$rt" \
		AGENT_DISPLAY_IN_CONTAINER=1 \
		GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=safe.directory GIT_CONFIG_VALUE_0="$repo" \
		npm_config_store_dir="$home/.local/share/pnpm/store" \
		PLAYWRIGHT_BROWSERS_PATH="$PLAYWRIGHT_BROWSERS_PATH" \
		GOTOOLCHAIN=local \
		PATH="/usr/local/bin:/usr/bin:/bin" "$@"
}

# The test groups, in the order `test` runs them when it is given none.
# Each one stands alone on the system that setup makes, so CI runs each
# as a job of its own and one failing doesn't stop the others.
test_groups="lint unit race integration e2e e2e-real build"

# step CMD...: run CMD as the CI user, folded in the job's log.
step() {
	echo "::group::$*"
	"$repo/scripts/ci.sh" as-user "$@"
	echo "::endgroup::"
}

# Playwright's Chromium, once per run. It needs system libraries, which
# only root can install; the browser itself goes to
# PLAYWRIGHT_BROWSERS_PATH. playwright comes from the frontend's
# dependencies.
playwright_browser() {
	[ -z "${playwright_installed:-}" ] || return 0
	step make web-install
	(cd web && pnpm exec playwright install --with-deps chromium)
	chown -R "$CI_USER:$CI_USER" "$PLAYWRIGHT_BROWSERS_PATH"
	playwright_installed=1
}

run_group() {
	case $1 in
	lint)
		step make check
		# lint installs the frontend's dependencies for its pnpm lint.
		step make lint
		# The darwin build, type-checked here; CI's macos job runs its tests.
		step make vet-darwin
		;;
	unit) step make unit ;;
	race) step make race ;;
	integration)
		step make web
		step make integration-local
		;;
	e2e)
		playwright_browser
		step make e2e
		;;
	e2e-real)
		playwright_browser
		step make e2e-real
		;;
	build)
		step make dist
		step make build-min-go
		;;
	*) die "test: no group $1; the groups are: $test_groups" ;;
	esac
}

# run_tests [GROUP...]: the named groups, or all of them.
run_tests() {
	cd "$repo"
	# shellcheck disable=SC2086 # one word per group
	[ $# -gt 0 ] || set -- $test_groups
	for g in "$@"; do
		case " $test_groups " in
		*" $g "*) ;;
		*) die "test: no group $g; the groups are: $test_groups" ;;
		esac
	done
	# Give the workspace back to root at the end, pass or fail, so later
	# steps that run as root (the checkout action's post step, artifact
	# uploads) own the files they touch.
	if [ "$(id -u)" = 0 ]; then
		trap 'chown -R 0:0 "$repo"' EXIT
	fi
	for g in "$@"; do
		run_group "$g"
	done
}

check() {
	shellcheck -x "$repo/scripts/ci.sh" "$repo/scripts/itest.sh" "$repo/scripts/release.sh" \
		"$repo/scripts/install.sh" "$repo/docker/install-go.sh" "$repo/docker/fake-hostsvc/agent-display-fake-hostsvc"
	packages >/dev/null
	want=go$(sed -n 's/^GO_VERSION=//p' "$repo/docker/go-toolchain")
	have=$(sed -n 's/^toolchain //p' "$repo/go.mod")
	[ "$have" = "$want" ] || die "go.mod has toolchain ${have:-(none)}, docker/go-toolchain pins $want"
}

# govulncheck -mode=binary on each release binary. Binary mode looks at
# the standard library and modules actually linked in, so an old Go
# release shows up here even when the source is clean.
vulncheck() {
	bins=$(find "$repo/dist" -maxdepth 1 \( -name 'agent-display-linux-*' -o -name 'agent-display-darwin-*' \) -type f 2>/dev/null | sort)
	[ -n "$bins" ] || die "no dist/agent-display-* binaries; run make dist first"
	gobin=${GOBIN:-$("$GO" env GOPATH)/bin}
	if [ ! -x "$gobin/govulncheck" ] || ! "$gobin/govulncheck" -version 2>/dev/null | grep -q "govulncheck@$GOVULNCHECK_VERSION"; then
		GOBIN=$gobin "$GO" install "golang.org/x/vuln/cmd/govulncheck@$GOVULNCHECK_VERSION"
	fi
	status=0
	for b in $bins; do
		echo "govulncheck -mode=binary ${b#"$repo"/}"
		"$gobin/govulncheck" -mode=binary "$b" || status=1
	done
	[ "$status" = 0 ] || die "govulncheck reported vulnerabilities"
}

case ${1:-} in
packages) packages ;;
setup) setup ;;
as-user)
	shift
	[ $# -gt 0 ] || die "usage: scripts/ci.sh as-user CMD..."
	as_user "$@"
	;;
test)
	shift
	run_tests "$@"
	;;
check) check ;;
vulncheck) vulncheck ;;
install-node)
	[ $# -eq 2 ] || die "usage: scripts/ci.sh install-node PREFIX"
	install_node "$2"
	;;
install-pnpm)
	[ $# -eq 2 ] || die "usage: scripts/ci.sh install-pnpm DIR"
	install_pnpm "$2"
	;;
-h | --help) usage ;;
*)
	usage >&2
	exit 2
	;;
esac
