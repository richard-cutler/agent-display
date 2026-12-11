#!/bin/sh
# Install agent-display and a desktop launcher for its dashboard.
#
#   sh install.sh [options] [BINARY]
#
# With BINARY, installs that file; otherwise downloads the release binary
# for this OS and architecture from GitHub and checks it against the
# release's SHA256SUMS. Then it offers the browsers on this machine that
# have an app mode (--app=URL), the default browser first, and installs a
# launcher that opens the dashboard in the chosen one: a .desktop file on
# Linux, ~/Applications/Agent Display.app on macOS. Run with --help for
# the options.
#
# It writes only under your home directory (and --prefix), records every
# file it writes, and --uninstall removes exactly those files.
#
# AGENT_DISPLAY_INSTALL_OS (Linux or Darwin) replaces `uname -s`; it is
# for testing the macOS branch on Linux and nothing else.
set -eu

repo_url=https://github.com/richard-cutler/agent-display
bundle_id=io.github.richard-cutler.agent-display
app_name="Agent Display"
tab=$(printf '\t')

usage() {
	cat <<'EOF'
usage: install.sh [options] [BINARY]

Installs agent-display into PREFIX/bin and a launcher that opens the
dashboard in a browser's app mode. BINARY is a local agent-display
binary; without it the release binary is downloaded and verified.

options:
  --prefix DIR        install into DIR/bin (default ~/.local)
  --version vX.Y.Z    download that release (default: the latest)
  --browser NAME|PATH use this browser for the launcher without asking:
                      chrome, chromium, edge, brave, vivaldi, or the path
                      of a browser executable (or of a .app on macOS)
  --yes               don't ask; take the default browser, or the first
                      one found
  --no-launcher       install only the binary
  --skill             also copy the agent skill to ~/.claude/skills/agent-display
  --uninstall         remove everything an earlier run installed
  -h, --help          show this help
EOF
}

die() {
	echo "install.sh: $*" >&2
	exit 1
}

say() {
	echo "$*"
}

# sh_quote S: S as one single-quoted shell word.
sh_quote() {
	printf "'%s'" "$(printf '%s' "$1" | sed "s/'/'\\\\''/g")"
}

target_os() {
	os=${AGENT_DISPLAY_INSTALL_OS:-$(uname -s)}
	case $os in
	Linux) echo linux ;;
	Darwin) echo darwin ;;
	*) die "unsupported system $os; agent-display runs on Linux and macOS" ;;
	esac
}

target_arch() {
	m=$(uname -m)
	# A shell under Rosetta reports x86_64 on Apple silicon.
	if [ "$m" = x86_64 ] && [ "$(sysctl -n sysctl.proc_translated 2>/dev/null || echo 0)" = 1 ]; then
		m=arm64
	fi
	case $m in
	x86_64 | amd64) echo amd64 ;;
	aarch64 | arm64) echo arm64 ;;
	*) die "no release binary for architecture $m" ;;
	esac
}

# Where the install record lives: one absolute path per line, every file
# this script wrote.
record_file() {
	if [ "$OS" = darwin ]; then
		echo "$HOME/Library/Application Support/agent-display/installed"
	else
		echo "${XDG_DATA_HOME:-$HOME/.local/share}/agent-display/installed"
	fi
}

# record PATH: add PATH to the install record, at once, so a later
# failure still leaves it listed for --uninstall.
record() {
	rf=$(record_file)
	mkdir -p "$(dirname "$rf")"
	grep -qxF "$1" "$rf" 2>/dev/null || printf '%s\n' "$1" >>"$rf"
}

sha256() {
	if [ "$OS" = darwin ] && command -v shasum >/dev/null 2>&1; then
		shasum -a 256 "$1" | cut -d' ' -f1
	elif command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$1" | cut -d' ' -f1
	elif command -v shasum >/dev/null 2>&1; then
		shasum -a 256 "$1" | cut -d' ' -f1
	else
		die "neither sha256sum nor shasum is installed, so the download can't be checked"
	fi
}

# verify FILE NAME SUMS: FILE's SHA-256 is the one SUMS lists for NAME.
verify() {
	want=$(awk -v n="$2" '$2 == n || $2 == "*" n { print $1; exit }' "$3")
	[ -n "$want" ] || die "$3 has no entry for $2"
	have=$(sha256 "$1")
	[ "$have" = "$want" ] || die "$2 does not match SHA256SUMS (got $have, want $want)"
}

fetch() {
	if command -v curl >/dev/null 2>&1; then
		curl -fsSL -o "$2" "$1" || die "downloading $1 failed"
	elif command -v wget >/dev/null 2>&1; then
		wget -q -O "$2" "$1" || die "downloading $1 failed"
	else
		die "neither curl nor wget is installed"
	fi
}

release_url() {
	if [ -n "$version" ]; then
		echo "$repo_url/releases/download/$version/$1"
	else
		echo "$repo_url/releases/latest/download/$1"
	fi
}

# fetch_asset NAME: download release asset NAME into $work and check it.
fetch_asset() {
	[ -f "$work/SHA256SUMS" ] || fetch "$(release_url SHA256SUMS)" "$work/SHA256SUMS"
	fetch "$(release_url "$1")" "$work/$1"
	verify "$work/$1" "$1" "$work/SHA256SUMS"
}

install_binary() {
	asset=agent-display-$OS-$ARCH
	if [ -n "$binary" ]; then
		[ -f "$binary" ] || die "$binary is not a file"
		src=$binary
		# A binary from an unpacked release is checked against the
		# SHA256SUMS next to it.
		sums=$(dirname "$binary")/SHA256SUMS
		if [ -f "$sums" ] && grep -q "  $(basename "$binary")\$" "$sums"; then
			verify "$binary" "$(basename "$binary")" "$sums"
			say "checked $(basename "$binary") against $sums"
		fi
	else
		say "downloading $asset (${version:-latest}) from $repo_url/releases"
		fetch_asset "$asset"
		src=$work/$asset
	fi
	chmod 0755 "$src" 2>/dev/null || true
	v=$("$src" version 2>/dev/null) || die "$src does not run here; is it the $OS-$ARCH binary?"
	mkdir -p "$bindir"
	cp "$src" "$bindir/.agent-display.new"
	chmod 0755 "$bindir/.agent-display.new"
	mv -f "$bindir/.agent-display.new" "$bin"
	record "$bin"
	say "installed $v to $bin"
	case ":$PATH:" in
	*":$bindir:"*) ;;
	*) say "note: $bindir is not on your PATH; add it to use agent-display from a shell" ;;
	esac
}

install_skill() {
	dest=$HOME/.claude/skills/agent-display
	src=
	if [ -n "$binary" ] && [ -f "$(dirname "$binary")/SKILL.md" ]; then
		src=$(dirname "$binary")/SKILL.md
		sums=$(dirname "$binary")/SHA256SUMS
		[ ! -f "$sums" ] || verify "$src" SKILL.md "$sums"
	elif [ -f "$script_dir/../skills/agent-display/SKILL.md" ]; then
		src=$script_dir/../skills/agent-display/SKILL.md
	else
		fetch_asset SKILL.md
		src=$work/SKILL.md
	fi
	mkdir -p "$dest"
	cp "$src" "$dest/SKILL.md"
	record "$dest/SKILL.md"
	say "installed the agent skill to $dest/SKILL.md"
}

# Browsers. Each found browser is one line in $work/browsers:
#   ID <tab> FORM <tab> LABEL <tab> KIND <tab> TARGET
# ID is chrome, chromium, edge, brave or vivaldi; FORM is native,
# flatpak or snap; KIND says how the launcher starts it: exec (TARGET is
# an executable), flatpak (TARGET is the app ID) or macapp (TARGET is a
# .app bundle, started with open -na).

add_browser() {
	printf '%s\t%s\t%s\t%s\t%s\n' "$1" "$2" "$3" "$4" "$5" >>"$work/browsers"
}

# find_linux ID LABEL FLATPAK SNAP COMMAND...
find_linux() {
	id=$1 label=$2 fp=$3 snap=$4
	shift 4
	found=
	for c in "$@"; do
		if p=$(command -v "$c" 2>/dev/null) && [ -x "$p" ]; then
			found=$p
			break
		fi
	done
	case $found in
	/snap/bin/*) add_browser "$id" snap "$label (snap)" exec "$found" ;;
	?*) add_browser "$id" native "$label" exec "$found" ;;
	esac
	if [ -n "$snap" ] && [ -x "/snap/bin/$snap" ] && [ "$found" != "/snap/bin/$snap" ]; then
		add_browser "$id" snap "$label (snap)" exec "/snap/bin/$snap"
	fi
	if [ -n "$fp" ] && command -v flatpak >/dev/null 2>&1 && flatpak info "$fp" >/dev/null 2>&1; then
		add_browser "$id" flatpak "$label (flatpak)" flatpak "$fp"
	fi
}

find_browsers_linux() {
	find_linux chrome "Google Chrome" com.google.Chrome "" google-chrome-stable google-chrome
	find_linux chromium Chromium org.chromium.Chromium chromium chromium chromium-browser
	find_linux edge "Microsoft Edge" com.microsoft.Edge "" microsoft-edge-stable microsoft-edge
	find_linux brave Brave com.brave.Browser brave brave-browser brave
	find_linux vivaldi Vivaldi com.vivaldi.Vivaldi vivaldi vivaldi-stable vivaldi
}

find_browsers_darwin() {
	for spec in "chrome:Google Chrome" "chromium:Chromium" "edge:Microsoft Edge" "brave:Brave Browser" "vivaldi:Vivaldi"; do
		id=${spec%%:*}
		name=${spec#*:}
		for dir in /Applications "$HOME/Applications"; do
			if [ -x "$dir/$name.app/Contents/MacOS/$name" ]; then
				add_browser "$id" native "$name" macapp "$dir/$name.app"
				break
			fi
		done
	done
}

# default_linux: ID and FORM of the default browser, from its desktop
# file name, or nothing.
default_linux() {
	command -v xdg-settings >/dev/null 2>&1 || return 0
	d=$(xdg-settings get default-web-browser 2>/dev/null | tr "[:upper:]" "[:lower:]") || return 0
	case $d in
	com.google.chrome*) echo "chrome flatpak" ;;
	google-chrome*) echo "chrome native" ;;
	org.chromium.chromium*) echo "chromium flatpak" ;;
	chromium_*) echo "chromium snap" ;;
	chromium*) echo "chromium native" ;;
	com.microsoft.edge*) echo "edge flatpak" ;;
	microsoft-edge*) echo "edge native" ;;
	com.brave.browser*) echo "brave flatpak" ;;
	brave_*) echo "brave snap" ;;
	brave*) echo "brave native" ;;
	com.vivaldi.vivaldi*) echo "vivaldi flatpak" ;;
	vivaldi_*) echo "vivaldi snap" ;;
	vivaldi*) echo "vivaldi native" ;;
	esac
}

# default_darwin: ID of the default browser, from the LaunchServices
# handler for https (then http) in the user's preferences, or nothing.
# Safari, the default when no handler is set, has no app mode.
default_darwin() {
	ls_plist=$HOME/Library/Preferences/com.apple.LaunchServices/com.apple.launchservices.secure.plist
	[ -f "$ls_plist" ] && command -v plutil >/dev/null 2>&1 || return 0
	handler=$(plutil -convert xml1 -o - "$ls_plist" 2>/dev/null | ls_handler) || return 0
	case $(printf '%s' "$handler" | tr "[:upper:]" "[:lower:]") in
	com.google.chrome) echo "chrome native" ;;
	org.chromium.chromium) echo "chromium native" ;;
	com.microsoft.edgemac) echo "edge native" ;;
	com.brave.browser) echo "brave native" ;;
	com.vivaldi.vivaldi) echo "vivaldi native" ;;
	esac
}

# ls_handler: read the LaunchServices preferences as an XML plist on
# stdin and print LSHandlerRoleAll of the https handler, or of the http
# handler if there is no https one. Each handler is a dict two levels
# down; its LSHandlerPreferredVersions dict, a level further, is skipped.
ls_handler() {
	awk '
	function val(s) { sub(/^[ \t]*<string>/, "", s); sub(/<\/string>.*/, "", s); return s }
	/<dict>/ { depth++; if (depth == 2) { scheme = ""; role = "" } next }
	/<dict\/>/ { next }
	/<\/dict>/ {
		if (depth == 2 && role != "") {
			if (scheme == "https") https = role
			if (scheme == "http") http = role
		}
		depth--; next
	}
	depth == 2 && /<key>/ { key = $0; sub(/^[ \t]*<key>/, "", key); sub(/<\/key>.*/, "", key); next }
	depth == 2 && /<string>/ {
		if (key == "LSHandlerURLScheme") scheme = val($0)
		if (key == "LSHandlerRoleAll") role = val($0)
		key = ""; next
	}
	END { if (https != "") print https; else if (http != "") print http }
	'
}

# order_browsers: put the default browser first in $work/browsers and
# mark it; DEFAULT_LABEL is its label, or empty.
order_browsers() {
	default_label=
	[ -s "$work/browsers" ] || return 0
	if [ "$OS" = darwin ]; then def=$(default_darwin); else def=$(default_linux); fi
	[ -n "$def" ] || return 0
	did=${def% *}
	dform=${def#* }
	line=$(awk -F "$tab" -v i="$did" -v f="$dform" '$1 == i && $2 == f { print; exit }' "$work/browsers")
	[ -n "$line" ] || line=$(awk -F "$tab" -v i="$did" '$1 == i { print; exit }' "$work/browsers")
	[ -n "$line" ] || return 0
	default_label=$(printf '%s\n' "$line" | cut -f3)
	{
		printf '%s\n' "$line"
		grep -vxF "$line" "$work/browsers" || true
	} >"$work/browsers.sorted"
	mv "$work/browsers.sorted" "$work/browsers"
}

# choose_browser: set KIND and TARGET (and LABEL) from --browser, --yes
# or the user's answer. Returns 1 to install no launcher.
choose_browser() {
	: >"$work/browsers"
	if [ "$OS" = darwin ]; then find_browsers_darwin; else find_browsers_linux; fi
	order_browsers

	if [ -n "$browser" ]; then
		case $browser in
		*/*)
			case $browser in
			*.app | *.app/)
				[ "$OS" = darwin ] || die "--browser $browser: a .app works only on macOS"
				[ -d "$browser" ] || die "--browser $browser is not an app bundle"
				KIND=macapp TARGET=${browser%/}
				;;
			*)
				if [ ! -f "$browser" ] || [ ! -x "$browser" ]; then
					die "--browser $browser is not an executable file"
				fi
				KIND=exec TARGET=$browser
				;;
			esac
			case $TARGET in /*) ;; *) TARGET=$(cd "$(dirname "$TARGET")" && pwd)/$(basename "$TARGET") ;; esac
			LABEL=$TARGET
			return 0
			;;
		esac
		want=$(printf '%s' "$browser" | tr "[:upper:]" "[:lower:]")
		line=$(awk -F "$tab" -v w="$want" 'tolower($1) == w || tolower($3) == w { print; exit }' "$work/browsers")
		[ -n "$line" ] || die "--browser $browser: no such browser found here; give chrome, chromium, edge, brave, vivaldi or a path"
		set_choice "$line"
		return 0
	fi

	n=$(wc -l <"$work/browsers" | tr -d ' ')
	if [ "$n" = 0 ]; then
		say "no browser with an app mode found (Google Chrome, Chromium, Microsoft Edge, Brave, Vivaldi); skipping the launcher"
		say "run install.sh again with --browser PATH to name one"
		return 1
	fi
	if [ "$yes" = 1 ] || ! (: </dev/tty) 2>/dev/null; then
		[ "$yes" = 1 ] || say "no terminal to ask on; using the first browser (--browser picks another)"
		set_choice "$(head -n1 "$work/browsers")"
		return 0
	fi

	say "Open the dashboard with which browser?"
	i=0
	while IFS= read -r line; do
		i=$((i + 1))
		label=$(printf '%s\n' "$line" | cut -f3)
		if [ "$label" = "$default_label" ]; then
			say "  $i) $label (default browser)"
		else
			say "  $i) $label"
		fi
	done <"$work/browsers"
	say "  0) no launcher"
	while :; do
		printf 'choice [1]: '
		IFS= read -r answer </dev/tty || answer=0
		case ${answer:-1} in
		0) return 1 ;;
		*[!0-9]*) ;;
		*)
			if [ "${answer:-1}" -le "$n" ]; then
				set_choice "$(sed -n "${answer:-1}p" "$work/browsers")"
				return 0
			fi
			;;
		esac
		say "type a number from 0 to $n"
	done
}

set_choice() {
	LABEL=$(printf '%s\n' "$1" | cut -f3)
	KIND=$(printf '%s\n' "$1" | cut -f4)
	TARGET=$(printf '%s\n' "$1" | cut -f5)
}

# browser_command: the launcher's line that starts the chosen browser
# with the dashboard link in $url.
browser_command() {
	case $KIND in
	exec) printf 'exec %s --app="%s"\n' "$(sh_quote "$TARGET")" "\$url" ;;
	flatpak) printf 'exec flatpak run %s --app="%s"\n' "$(sh_quote "$TARGET")" "\$url" ;;
	# -n starts a new instance even when the browser is running (without
	# it the arguments are dropped); that instance hands the URL to the
	# running one and exits.
	macapp) printf 'exec /usr/bin/open -na %s --args --app="%s"\n' "$(sh_quote "$TARGET")" "\$url" ;;
	esac
}

notify_command() {
	if [ "$OS" = darwin ]; then
		# argv keeps the message out of the AppleScript source.
		printf '%s\n' "/usr/bin/osascript -e 'on run argv' -e 'display notification (item 1 of argv) with title \"$app_name\"' -e 'end run' \"\$msg\" >/dev/null 2>&1 || true"
	else
		icon_opt=
		[ -z "${icon:-}" ] || icon_opt="-i $(sh_quote "$icon") "
		printf '%s\n' "! command -v notify-send >/dev/null 2>&1 || notify-send $icon_opt'$app_name' \"\$msg\" || true"
	fi
}

write_launcher() {
	tmp=$bindir/.agent-display-launcher.new
	{
		echo '#!/bin/sh'
		echo "# Written by agent-display's install.sh: opens the dashboard in $LABEL's"
		echo '# app mode, or shows why it can'"'"'t (no session running) as a notification.'
		echo "bin=$(sh_quote "$bin")"
		cat <<'EOF'
err=$(mktemp "${TMPDIR:-/tmp}/agent-display-launcher.XXXXXX") || exit 1
if url=$("$bin" open --url 2>"$err"); then
	rm -f "$err"
EOF
		printf '\t%s\n' "$(browser_command)"
		cat <<'EOF'
fi
msg=$(sed "s/^agent-display: //" "$err")
rm -f "$err"
[ -n "$msg" ] || msg="agent-display open --url failed"
echo "$msg" >&2
EOF
		notify_command
		echo 'exit 1'
	} >"$tmp"
	chmod 0755 "$tmp"
	mv -f "$tmp" "$launcher"
	record "$launcher"
}

# desktop_exec S: S quoted for a .desktop file's Exec key. The value is
# unescaped twice: as a string (\\ is one backslash), then as a quoted
# argument (\", \`, \$ and \\), so a backslash is written as four and
# the other three as two backslashes and the character. A literal % is
# %% whether quoted or not.
desktop_exec() {
	case $1 in
	*[!A-Za-z0-9/._+-]*) printf '"%s"' "$(printf '%s' "$1" | sed -e 's/\\/\\\\\\\\/g' -e 's/["`$]/\\\\&/g' -e 's/%/%%/g')" ;;
	*) printf '%s' "$1" ;;
	esac
}

write_icon() {
	icon=$data_home/icons/hicolor/scalable/apps/agent-display.svg
	mkdir -p "$(dirname "$icon")"
	# web/public/favicon.svg
	cat >"$icon" <<'EOF'
<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 32 32">
  <title>agent-display</title>
  <rect x="2" y="4" width="28" height="20" rx="3.5" fill="#0b6e78"/>
  <rect x="5" y="7" width="22" height="14" rx="1.5" fill="#12272b"/>
  <path d="M12 28h8M16 24v4" fill="none" stroke="#0b6e78" stroke-width="3" stroke-linecap="round"/>
  <path d="M12 9.5l9 5.2-3.9.9 2 3.6-1.9 1-2-3.6-2.7 2.8z" fill="#fff"/>
</svg>
EOF
	record "$icon"
}

install_launcher_linux() {
	write_icon
	write_launcher
	apps=$data_home/applications
	desktop=$apps/agent-display.desktop
	mkdir -p "$apps"
	cat >"$desktop" <<EOF
[Desktop Entry]
Type=Application
Name=$app_name
Comment=Watch and take over agent-display desktops
Exec=$(desktop_exec "$launcher")
Icon=$icon
Terminal=false
Categories=Development;
EOF
	record "$desktop"
	! command -v update-desktop-database >/dev/null 2>&1 || update-desktop-database "$apps" 2>/dev/null || true
	say "installed the launcher: $desktop (opens $LABEL)"
}

install_launcher_darwin() {
	write_launcher
	app=$HOME/Applications/$app_name.app
	rm -rf "$app.new"
	mkdir -p "$app.new/Contents/MacOS"
	cat >"$app.new/Contents/Info.plist" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>CFBundleDevelopmentRegion</key>
	<string>en</string>
	<key>CFBundleDisplayName</key>
	<string>$app_name</string>
	<key>CFBundleExecutable</key>
	<string>agent-display-launcher</string>
	<key>CFBundleIdentifier</key>
	<string>$bundle_id</string>
	<key>CFBundleInfoDictionaryVersion</key>
	<string>6.0</string>
	<key>CFBundleName</key>
	<string>$app_name</string>
	<key>CFBundlePackageType</key>
	<string>APPL</string>
	<key>CFBundleShortVersionString</key>
	<string>1.0</string>
	<key>CFBundleVersion</key>
	<string>1</string>
</dict>
</plist>
EOF
	{
		echo '#!/bin/sh'
		echo "exec $(sh_quote "$launcher")"
	} >"$app.new/Contents/MacOS/agent-display-launcher"
	chmod 0755 "$app.new/Contents/MacOS/agent-display-launcher"
	rm -rf "$app"
	mv "$app.new" "$app"
	record "$app"
	say "installed the launcher: $app (opens $LABEL)"
}

uninstall() {
	rf=$(record_file)
	[ -f "$rf" ] || die "no install record at $rf, so there is nothing to remove"
	while IFS= read -r p; do
		case $p in
		/*) ;;
		*) continue ;;
		esac
		case $p in
		*"/$app_name.app")
			[ -d "$p" ] && rm -rf "$p" && say "removed $p"
			;;
		*)
			if [ -f "$p" ] || [ -L "$p" ]; then
				rm -f "$p" && say "removed $p"
			fi
			case $p in
			*/applications/*.desktop)
				! command -v update-desktop-database >/dev/null 2>&1 || update-desktop-database "$(dirname "$p")" 2>/dev/null || true
				;;
			*/.claude/skills/agent-display/SKILL.md) rmdir "$(dirname "$p")" 2>/dev/null || true ;;
			esac
			;;
		esac
	done <"$rf"
	rm -f "$rf"
	rmdir "$(dirname "$rf")" 2>/dev/null || true
	say "agent-display is uninstalled; its config and state directories are left as they are"
}

[ -n "${HOME:-}" ] || die "HOME is not set"
prefix=$HOME/.local
version=
browser=
yes=0
launcher_wanted=1
skill=0
do_uninstall=0
binary=
while [ $# -gt 0 ]; do
	case $1 in
	--prefix) [ $# -ge 2 ] || die "--prefix needs a directory"; prefix=$2; shift ;;
	--prefix=*) prefix=${1#*=} ;;
	--version) [ $# -ge 2 ] || die "--version needs a release tag"; version=$2; shift ;;
	--version=*) version=${1#*=} ;;
	--browser) [ $# -ge 2 ] || die "--browser needs a name or path"; browser=$2; shift ;;
	--browser=*) browser=${1#*=} ;;
	--yes | -y) yes=1 ;;
	--no-launcher) launcher_wanted=0 ;;
	--skill) skill=1 ;;
	--uninstall) do_uninstall=1 ;;
	-h | --help) usage; exit 0 ;;
	--) shift; break ;;
	-*) die "unknown option $1; see --help" ;;
	*) [ -z "$binary" ] || die "more than one BINARY"; binary=$1 ;;
	esac
	shift
done
if [ $# -gt 0 ]; then
	if [ -n "$binary" ] || [ $# -gt 1 ]; then die "more than one BINARY"; fi
	binary=$1
fi
case $version in "" | v*) ;; *) version=v$version ;; esac

OS=$(target_os)
if [ "$do_uninstall" = 1 ]; then
	uninstall
	exit 0
fi
ARCH=$(target_arch)
case $prefix in /*) ;; *) prefix=$(pwd)/$prefix ;; esac
case $binary in "" | /*) ;; *) binary=$(pwd)/$binary ;; esac
script_dir=$(cd "$(dirname "$0")" 2>/dev/null && pwd) || script_dir=
bindir=$prefix/bin
bin=$bindir/agent-display
launcher=$bindir/agent-display-launcher
data_home=${XDG_DATA_HOME:-$HOME/.local/share}

work=$(mktemp -d "${TMPDIR:-/tmp}/agent-display-install.XXXXXX")
trap 'rm -rf "$work"' EXIT

# Ask first, so a bad --browser or a change of mind installs nothing.
launcher_chosen=0
if [ "$launcher_wanted" = 1 ] && choose_browser; then
	launcher_chosen=1
fi
install_binary
[ "$skill" = 0 ] || install_skill
if [ "$launcher_chosen" = 1 ]; then
	if [ "$OS" = darwin ]; then install_launcher_darwin; else install_launcher_linux; fi
fi
say "to remove it all: sh install.sh --uninstall"
