# The environment on a session's desktop

`run`, `run --detach`, `exec`, `shell` and `env` all build the environment the same way. With the native X11 backend they start from the caller's environment, so test runners keep the project's PATH and variables, then set the variables below and remove a few others. `env` prints only the changes. The Docker backend starts from much less, as [With the Docker backend](#with-the-docker-backend) describes.

## What `run` sets

```
DISPLAY=:<n>
XAUTHORITY=<session dir>/Xauthority
WAYLAND_DISPLAY=/dev/null/agent-display-no-wayland
XDG_SESSION_TYPE=x11
GDK_BACKEND=x11
QT_QPA_PLATFORM=xcb
SDL_VIDEODRIVER=x11
ELECTRON_OZONE_PLATFORM_HINT=x11
MOZ_ENABLE_WAYLAND=0
XDG_CURRENT_DESKTOP=openbox
XDG_SESSION_DESKTOP=openbox
DESKTOP_SESSION=openbox
XDG_BACKEND=x11
XDG_MENU_PREFIX=
NO_AT_BRIDGE=1
GTK_A11Y=none
GSETTINGS_BACKEND=memory
AGENT_DISPLAY_SESSION=<name>
AGENT_DISPLAY_RUN=<pid>:<start of the run>
DBUS_SESSION_BUS_ADDRESS=<the session's private bus, or disabled: without dbus-daemon>
PATH=<shim dir>/bin:<your PATH>
BROWSER=<shim dir>/bin/xdg-open
GIO_LAUNCH_DESKTOP=<shim dir>/bin/gio-launch-desktop
XDG_DATA_DIRS=<shim dir>/share:<your XDG_DATA_DIRS, or /usr/local/share:/usr/share>
```

`<session dir>` is `$XDG_RUNTIME_DIR/agent-display/sessions/<name>` and `<shim dir>` is `$XDG_RUNTIME_DIR/agent-display/shims/<name>-<pid>-<start>`, where the pid and start time are the session process's. With the Docker backend both are directories inside the container, under `/tmp/agent-display/d/`.

While a managed browser started by [`browser`](commands.md#browser) runs, `AGENT_DISPLAY_CDP_URL` holds its endpoint too.

The toolkit variables (`GDK_BACKEND`, `QT_QPA_PLATFORM`, `SDL_VIDEODRIVER`, `ELECTRON_OZONE_PLATFORM_HINT`, `MOZ_ENABLE_WAYLAND`) tell GTK, Qt, SDL, Electron and Firefox to use X11 even when your own session is Wayland. The desktop variables describe the session's desktop as openbox on X11, and the empty `XDG_MENU_PREFIX` replaces a prefix from your desktop, which would make menu libraries look for your desktop's menu file.

`PATH`, `BROWSER`, `GIO_LAUNCH_DESKTOP` and `XDG_DATA_DIRS` lead to the session's link shims and desktop files. [docs/links.md](links.md) describes what they do.

## What `run` removes

- `WAYLAND_SOCKET`.
- The compositor variables `HYPRLAND_INSTANCE_SIGNATURE`, `HYPRLAND_CMD`, `SWAYSOCK`, `I3SOCK` and `NIRI_SOCKET`. With them a program could ask your real desktop to open windows, run commands or move focus.
- The desktop session hints `DE`, `DESKTOP`, `KDE_FULL_SESSION`, `KDE_SESSION_VERSION`, `KDE_SESSION_UID`, `GNOME_DESKTOP_SESSION_ID`, `MATE_DESKTOP_SESSION_ID` and `LXQT_SESSION_CONFIG`. Every copy of `xdg-open` reads them, and each one makes it hand links to that desktop's own opener.

Your own `DBUS_SESSION_BUS_ADDRESS` is always replaced, as described below.

## Wayland

`WAYLAND_DISPLAY` is set to a path that can't exist. Removing it would not be enough: without the variable libwayland tries `$XDG_RUNTIME_DIR/wayland-0`, which is the real compositor on GNOME and KDE.

A program that picks a Wayland tool only because `WAYLAND_DISPLAY` is set tries Wayland on a session's desktop and fails. neovim's clipboard provider, for one, chooses `wl-copy` when it is installed and doesn't fall back to xclip.

## The private bus

With dbus-daemon installed, each session runs a private D-Bus session bus, and `DBUS_SESSION_BUS_ADDRESS` names it. Nothing can be activated on it, so programs on the desktop get no portals, keyring, gvfs or accessibility bus. A request for such a service fails at once.

Without dbus-daemon the address is `disabled:`, which every D-Bus client fails on at once. An unset variable would make clients fall back to `$XDG_RUNTIME_DIR/bus`, your desktop's bus.

`NO_AT_BRIDGE=1` and `GTK_A11Y=none` keep GTK from looking for the accessibility bus.

## GSettings

`GSETTINGS_BACKEND=memory` keeps GSettings away from dconf. Programs on the desktop don't see your dconf settings (theme, fonts, keyboard and other preferences), and settings they change are lost when they exit.

## The AGENT_DISPLAY variables

| Variable | Set by | Meaning |
| --- | --- | --- |
| `AGENT_DISPLAY_SESSION` | `run`, `env`, or you | The session name. Commands use it when `-s` is not given, so programs started by `run` find their session. |
| `AGENT_DISPLAY_RUN` | `run` | Marks a program started through `run` and everything it starts. The session uses it to find programs at teardown. `env` leaves it out. |
| `AGENT_DISPLAY_CDP_URL` | `run`, `exec`, `shell`, `env` | The managed browser's CDP endpoint (`ws://127.0.0.1:PORT/TOKEN/devtools/browser`) while one started by [`browser`](commands.md#browser) runs. A value inherited from elsewhere is always dropped. |
| `AGENT_DISPLAY_OPENING` | `open-url` | How many `open-url` calls deep a program started by a link shim is. `open-url` refuses at depth 3, so an opener can't loop. |
| `AGENT_DISPLAY_CONFIG` | you | The config file to read in place of the default. The file must exist. |
| `AGENT_DISPLAY_LISTEN` | you | Overrides `dashboard.listen`. |
| `AGENT_DISPLAY_HELPER_BINARY` | you | A Linux agent-display binary for the Docker backend to copy into its container, in place of the one built in. A `make build` binary for macOS needs it, since only release builds embed the Linux binary: build one with `CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o bin/agent-display-linux-arm64 ./cmd/agent-display` and name it here. |

The session clears `AGENT_DISPLAY_RUN` from its own environment at start, so the helpers and the dashboard it starts never carry an outer session's value.

## With the Docker backend

With the Docker backend, programs run in the session's Linux container, where most of your environment would be wrong: your `PATH`, tool versions and paths describe your machine. So `run`, `exec` and `shell` don't pass your environment. A program in the container gets:

- the session's variables above, with `DISPLAY`, `XAUTHORITY`, the bus and the shims at their paths in the container. `XDG_DATA_DIRS` is left as the image has it.
- `PATH` as the shim directory, then `/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin`.
- your values of the variables in `session.forward_env`, by default `LANG`, `TZ` and `TERM`.
- the `-e` variables of the call: `-e NAME=VALUE` sets NAME, `-e NAME` passes your value (or removes NAME when you have none).
- the container's own: `HOME` at your home directory's path, and from the image `LANG=C.UTF-8`, which your `LANG` replaces, and `PLAYWRIGHT_BROWSERS_PATH=/opt/playwright`, where the image keeps Playwright's browsers.

`-e` and `forward_env` can't change the variables the session sets. The variables reach `docker exec` through its environment, with only their names on its command line, so a process listing doesn't show the values. `agent-display env` prints the session's variables with their container paths.

The window manager and the bus start with `HOME`, `PATH`, and your `LANG` and `TZ`. [docs/docker.md](docker.md#environment) describes the rest of the container.

## Single-instance programs

Programs with a single-instance socket are a gap. `google-chrome URL` with the default profile hands the URL to a Chrome already running on your desktop. VS Code (`code`) and other Electron apps that keep one instance per user do the same through a socket in `$XDG_RUNTIME_DIR`.

Give Chrome, Chromium and VS Code (`code`, `code-insiders`, `codium`, `vscodium`) their own `--user-data-dir`. Playwright does this for its browsers. `run` warns when the option is missing, also behind `env`, `nice`, `timeout` and the other wrappers that exec their argument. It doesn't look inside `sh -c`.

## Which toolkits are tested

An integration test starts a GTK program (zenity), a Qt program (featherpad) and Chromium from an environment that points at Wayland, and checks that their windows appear on the session's desktop. SDL, Electron and Firefox get the variables listed above, and no test starts one of them.
