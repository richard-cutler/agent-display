#!/bin/sh
# Check and publish the release files that `make release` puts in dist/.
#
#   scripts/release.sh check-go           fail unless Go is at least the release that
#                                         go.mod's toolchain line names (make release
#                                         runs it first)
#   scripts/release.sh verify             check dist/: the binaries static and for the
#                                         right architecture, built with that Go release or
#                                         newer (exactly that release when CI is set, as
#                                         GitHub Actions sets it), with the version set
#                                         (VERSION, if given), embedding the dashboard
#                                         frontend; the license files, SKILL.md, install.sh,
#                                         SHA256SUMS
#   scripts/release.sh publish [--dry-run]
#                                         create the GitHub release for the tag, with
#                                         generated release notes, or reuse the one that
#                                         exists, and upload every file in dist/, replacing
#                                         assets of the same name (so a re-run job works);
#                                         a tag with a - in it is a prerelease
#
# check-go and verify run the go command named by GO (default go).
#
# publish reads variables GitHub Actions sets in every step:
# GITHUB_REPOSITORY (owner/name), GITHUB_REF_NAME (the tag) and, if set,
# GITHUB_API_URL and GITHUB_SERVER_URL. GITHUB_TOKEN must be a token that
# may write the repository's contents (the job's own token with
# `permissions: contents: write`); a dry run needs none. It needs curl
# and jq.
set -eu

repo_root=$(cd "$(dirname "$0")/.." && pwd)
dist=$repo_root/dist
# The darwin binaries embed both Linux binaries as the Docker backend's
# helper (build tag embedhelper).
binaries="agent-display-linux-amd64 agent-display-linux-arm64 agent-display-darwin-amd64 agent-display-darwin-arm64"
licenses="LICENSE LICENSE.noVNC.txt LICENSE.MPL-2.0 LICENSE.pako.txt"
# The agent skill (skills/agent-display/SKILL.md), shipped as one file.
docs="SKILL.md"
# The installer (scripts/install.sh).
installer="install.sh"
GO=${GO:-go}

die() {
	echo "release.sh: $*" >&2
	exit 1
}

# go_at_least HAVE WANT: whether Go version HAVE (go1.27.4) is WANT or
# newer. A development or unparsable version is not.
go_at_least() {
	printf '%s' "$1" | grep -qE '^go[0-9]+\.[0-9]+(\.[0-9]+)?$' || return 1
	[ "$(printf '%s\n%s\n' "$2" "$1" | sort -V | head -n1)" = "$2" ]
}

want_go() {
	w=$(sed -n 's/^toolchain //p' "$repo_root/go.mod")
	[ -n "$w" ] || die "go.mod has no toolchain line"
	echo "$w"
}

# With GOTOOLCHAIN=auto, the default, go switches to the toolchain line by
# itself. GOTOOLCHAIN=local with an older go, or an explicit older
# GOTOOLCHAIN, would build binaries with known vulnerabilities.
check_go() {
	want=$(want_go)
	have=$(cd "$repo_root" && "$GO" env GOVERSION) || die "$GO env GOVERSION failed"
	go_at_least "$have" "$want" || die "release builds need $want or newer (go.mod's toolchain line); $GO is $have"
	echo "building with $have"
}

verify() {
	want=$(want_go)
	for f in $binaries $licenses $docs $installer SHA256SUMS; do
		[ -s "$dist/$f" ] || die "dist/$f is missing or empty; run make release, which builds the frontend, the binaries, the license files, SKILL.md, install.sh and SHA256SUMS"
	done
	for f in $binaries; do
		arch=${f##*-}
		os=${f#agent-display-}
		os=${os%-*}
		info=$("$GO" version -m "$dist/$f") || die "dist/$f is not a Go binary"
		built=$(echo "$info" | sed -n '1s/^[^:]*: //p')
		if [ -n "${CI:-}" ]; then
			# CI builds with the pinned toolchain (docker/go-toolchain), so
			# anything else there means the pin was not used.
			[ "$built" = "$want" ] || die "dist/$f was built with $built; release builds in CI must use exactly $want"
		else
			go_at_least "$built" "$want" || die "dist/$f was built with $built, older than $want"
		fi
		echo "$info" | grep -q "GOARCH=$arch\$" || die "dist/$f is not built for $arch"
		echo "$info" | grep -q 'CGO_ENABLED=0$' || die "dist/$f was built with cgo"
		echo "$info" | grep -q "GOOS=$os\$" || die "dist/$f is not built for $os"
		if [ "$os" = darwin ]; then
			echo "$info" | grep -q -- '-tags=embedhelper$' || die "dist/$f was built without the embedhelper tag, so it has no Linux helper for the Docker backend"
		fi
		# -trimpath leaves -ldflags out of the build info, so look for the
		# version string itself.
		if [ -n "${VERSION:-}" ]; then
			LC_ALL=C grep -aqF "$VERSION" "$dist/$f" || die "dist/$f does not contain version $VERSION"
		fi
		# The embedded frontend's file names are in the binary (web/embed.go
		# embeds web/dist); a build without `pnpm build` has none.
		LC_ALL=C grep -aqF 'dist/assets/index-' "$dist/$f" || die "dist/$f does not embed the dashboard frontend; run make release, which runs pnpm build first"
	done
	native=dist/agent-display-linux-$("$GO" env GOARCH)
	if [ -x "$repo_root/$native" ]; then
		v=$("$repo_root/$native" version) || die "$native version failed"
		case $v in
		"agent-display dev "*) die "$native has no version set at link time: $v" ;;
		*"noVNC unknown"*) die "$native has no noVNC version: $v" ;;
		esac
		"$repo_root/$native" version --json | grep -q '"frontend":true' || die "$native says it has no dashboard frontend; run make release"
		echo "$v"
	fi
	grep -q 'Mozilla Public License Version 2.0' "$dist/LICENSE.MPL-2.0" || die "dist/LICENSE.MPL-2.0 is not the MPL-2.0 text"
	grep -q 'MPL 2.0' "$dist/LICENSE.noVNC.txt" || die "dist/LICENSE.noVNC.txt is not noVNC's license"
	grep -q 'MIT License' "$dist/LICENSE" || die "dist/LICENSE is not the MIT license"
	grep -q '^name: agent-display$' "$dist/SKILL.md" || die "dist/SKILL.md is not the agent-display skill"
	head -n1 "$dist/install.sh" | grep -qx "#!/bin/sh" || die "dist/install.sh is not the installer"
	for f in $binaries $licenses $docs $installer; do
		grep -q "  $f\$" "$dist/SHA256SUMS" || die "SHA256SUMS has no entry for $f"
	done
	(cd "$dist" && sha256sum --quiet -c SHA256SUMS) || die "SHA256SUMS does not match"
	echo "dist/ is complete: $binaries, $licenses, $docs, $installer, SHA256SUMS"
}

# api METHOD URL [curl options]: one authenticated GitHub REST API call.
# The reply body goes to $reply and the HTTP status to stdout.
api() {
	method=$1
	url=$2
	shift 2
	curl -sS -o "$reply" -w '%{http_code}' -X "$method" \
		-H "Authorization: Bearer $token" \
		-H 'Accept: application/vnd.github+json' \
		-H "X-GitHub-Api-Version: $api_version" \
		"$@" "$url"
}

# api_fail WHAT STATUS: stop, showing the message of GitHub's reply.
api_fail() {
	msg=$(jq -r '.message // empty' "$reply" 2>/dev/null || true)
	die "$1: HTTP $2${msg:+: $msg}"
}

publish() {
	dry=0
	case ${1:-} in
	--dry-run) dry=1 ;;
	"") ;;
	*) die "usage: scripts/release.sh publish [--dry-run]" ;;
	esac
	repo=${GITHUB_REPOSITORY:?GITHUB_REPOSITORY is not set}
	tag=${GITHUB_REF_NAME:?GITHUB_REF_NAME is not set}
	case $tag in
	v*) ;;
	*) die "GITHUB_REF_NAME $tag is not a v* tag" ;;
	esac
	server=${GITHUB_SERVER_URL:-https://github.com}
	api=${GITHUB_API_URL:-https://api.github.com}/repos/$repo
	api_version=2022-11-28
	token=${GITHUB_TOKEN:-}
	prerelease=false
	case $tag in *-*) prerelease=true ;; esac
	files="$binaries $licenses $docs $installer SHA256SUMS"
	verify

	if [ "$dry" = 1 ]; then
		echo "would look up the release: GET $api/releases/tags/$tag"
		echo "would create it if missing: POST $api/releases (tag_name=$tag, prerelease=$prerelease, generate_release_notes=true)"
		for f in $files; do
			echo "would upload dist/$f: POST https://uploads.github.com/repos/$repo/releases/<id>/assets?name=$f (after DELETE $api/releases/assets/<id> for an asset of that name)"
		done
		return
	fi
	[ -n "$token" ] || die "GITHUB_TOKEN is not set"
	command -v jq >/dev/null || die "jq is not installed"
	reply=$(mktemp)
	trap 'rm -f "$reply"' EXIT

	status=$(api GET "$api/releases/tags/$tag")
	case $status in
	200) ;;
	404)
		body=$(jq -n --arg tag "$tag" --argjson pre "$prerelease" \
			'{tag_name: $tag, name: $tag, draft: false, prerelease: $pre, generate_release_notes: true}')
		status=$(api POST "$api/releases" -H 'Content-Type: application/json' -d "$body")
		[ "$status" = 201 ] || api_fail "creating release $tag" "$status"
		;;
	*) api_fail "looking up release $tag" "$status" ;;
	esac
	release=$(cat "$reply")
	id=$(printf '%s' "$release" | jq -r '.id // empty')
	# upload_url is a URI template that ends in {?name,label}.
	upload=$(printf '%s' "$release" | jq -r '.upload_url // empty' | sed 's/{.*//')
	if [ -z "$id" ] || [ -z "$upload" ]; then
		die "no release id or upload URL in the API reply"
	fi

	for f in $files; do
		old=$(printf '%s' "$release" | jq -r --arg n "$f" '.assets[]? | select(.name == $n) | .id')
		for a in $old; do
			status=$(api DELETE "$api/releases/assets/$a")
			[ "$status" = 204 ] || api_fail "deleting the old $f" "$status"
		done
		status=$(api POST "$upload?name=$f" -H 'Content-Type: application/octet-stream' --data-binary "@$dist/$f")
		[ "$status" = 201 ] || api_fail "uploading $f" "$status"
		echo "uploaded $f"
	done
	echo "release $tag: $server/$repo/releases/tag/$tag"
}

case ${1:-} in
check-go) check_go ;;
verify) verify ;;
publish) shift; publish "$@" ;;
-h | --help) echo "usage: scripts/release.sh check-go | verify | publish [--dry-run]" ;;
*) die "usage: scripts/release.sh check-go | verify | publish [--dry-run]" ;;
esac
