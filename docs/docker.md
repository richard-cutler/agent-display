# The Docker backend

The Docker backend runs a session's X server, window manager and programs in a Linux container, while the session process, the CLI and the dashboard run on your machine. It is the default on macOS, which can't run X servers itself, and opt-in on Linux with `session.backend = "docker"` in the config.

On a Mac the agents run natively, so a session still finds its owner in the Mac's process tree and commands find their session without `-s`, as on Linux. Only what draws on the desktop runs in the container.

## Requirements

- Docker Desktop 4.34 or later, signed in, with Settings > Resources > Network > Enable host networking turned on. Or OrbStack.
- On Linux, Docker Engine, with your user allowed to use the daemon (the `docker` group).
- An amd64 or arm64 machine. The container runs natively for the daemon's architecture.

`agent-display doctor` checks the docker CLI and the daemon, says which runtime it found and whether the desktop image is built, and warns when the built-in Dockerfile changed since yours was copied from it. The container's port forwarding can only be checked by starting the container, so the first session does that.

## How it works

```
your machine                                  container (Linux, --net=host, your uid)
--------------------------------------------  --------------------------------------------
agent ─ agent-display CLI                      agent-display helper (the Linux binary)
          │ control.sock                         ├─ Xtigervnc :N on 127.0.0.1:5900+N, VNC password
        session process ───── docker exec ─────▶ ├─ openbox, the private bus, xdotool, xclip
          │ vnc.sock ── TCP 127.0.0.1:5900+N ──▶ ├─ programs from run, exec and shell
        dashboard                                └─ Chromium ◀─ CDP proxy on 127.0.0.1:9222+N
```

### The container

All of a user's Docker sessions share one container, `agent-display-<uid>`. The first session creates it from the desktop image and starts it, and it stops `docker.grace` (one minute by default) after the last session ends. It runs with `--rm`, so stopping it removes it.

Its first process is `agent-display helper container`, under Docker's `--init`, which reaps orphaned programs and stops the container once no desktop has been running for the grace period. A container that has never had a desktop waits at least a minute, whatever the grace, so the session that created it has time to start its desktop. A session that starts while the container is stopping waits for it to go and starts a new one.

The container is created with:

- `--net=host`, so every X server's VNC port and every managed browser's CDP port is on `127.0.0.1`. On Docker Desktop and OrbStack, which run containers in a VM, those ports are forwarded to the Mac's loopback. Programs in the container reach servers on your machine at `localhost` the same way.
- `--user UID:GID` with your own uid and gid, and `HOME` set to your home directory's path.
- your home directory, and each directory in `docker.mounts`, bind-mounted at the same path.
- `--shm-size=1g`, since Chromium and Xtigervnc need more than Docker's default 64 MB of `/dev/shm`.
- `--security-opt seccomp=unconfined`, for Chromium's sandbox (see [Security](#security)).

The container is labelled with a hash of its settings: the image, your uid and home directory, the mounts and the grace period. A session that finds a container with other settings removes it and creates a new one when no session uses it. When sessions still use it, it prints a warning and uses the container as it is until they end, with that container's home directory and mounts: a directory you have added to `docker.mounts` since isn't there yet, so `exec --cwd` and browser profiles in it fail until the container is recreated.

Image builds and container starts happen under `docker.lock` in the runtime directory, so sessions starting together share one container. A start that fails after Docker answered is recorded in `docker-start-failed` there, and sessions starting during the backoff (30 seconds, doubling up to 5 minutes) fail at once with the same error. A changed image or changed settings clear the backoff.

### The helper

Inside the container agent-display runs its own Linux binary, as the hidden `agent-display helper` command. On Linux that is the running binary. The macOS release binaries embed gzipped copies of the linux-amd64 and linux-arm64 binaries from the same build, about 9 MB together, and use the one matching the daemon. The session copies it into the container as `/opt/agent-display/agent-display-<hash>` whenever that file isn't there yet, so the helper always matches the CLI, and containers running an older helper keep working until they stop.

A development build for macOS has no embedded helpers. Build with `make dist`, which embeds them, or point `AGENT_DISPLAY_HELPER_BINARY` at a Linux agent-display binary for the daemon's architecture.

Each session runs one `helper display` through a long-lived `docker exec -i`. It picks a display number, starts Xtigervnc, openbox and the private bus with the same code as the native X11 backend, and answers the session's requests on its stdin and stdout. When the session stops, or dies and closes that pipe, the helper ends the desktop's programs and then the X server. If Xtigervnc exits or the container stops, the session exits 5, as when the desktop dies on the native backend.

### Display numbers and ports

Display `:N` serves VNC on `127.0.0.1` at `docker.vnc_port_base` + N, and the session's managed browser serves CDP at `session.cdp_base` + N. With the defaults (`display_base = 100`, `vnc_port_base = 5900`, `cdp_base = 9222`) the first session gets display `:100`, VNC port 6000 and CDP port 9322.

A container in a VM can't see which ports are taken on the Mac, so the session checks the first 256 display numbers from `session.display_base` on your machine and tells the helper which ones to skip. If the CDP port is taken by the time `browser` runs, the browser gets the next free port.

### VNC

Each session has a random 8-character VNC password, kept in `vnc-password` (mode 0600) in the session directory and given to Xtigervnc as a password file in the container. The session authenticates to the VNC port itself and serves the authenticated stream on the session's `vnc.sock`, a 0600 Unix socket, as the native backend does. The dashboard, `shot` and the viewers use that socket and never handle the password.

### Files and your user

Programs in the container run as your uid and gid with `HOME` at your home directory's path, so files they write in your home directory belong to you and your dotfiles apply. Paths are the same inside and outside, so a path an agent passes to `run`, `exec` or `shell` means the same file in the container.

`exec`, `run` and `shell` run in the caller's working directory (or `--cwd`). A directory outside your home directory and `docker.mounts` doesn't exist in the container, so the command fails before it starts:

```
agent-display: working directory /opt/work is not in a directory the container mounts (/Users/me); run from inside one, or add its directory to docker.mounts in the config
```

State that belongs to the container only, such as each display's X cookie, bus socket and link shims, is under `/tmp/agent-display` inside the container and disappears with it.

When agent-display creates the container it adds your user to the container's `/etc/passwd` and `/etc/group` (your login name, your uid and gid, your home directory, bash), so `whoami`, `ssh`, `git` and the session's bus work. The files stay root-owned and read-only to you. If the name is already taken in the image, the user is called `user<uid>` instead.

### Environment

Programs started by `exec`, `run` and `shell` don't get your whole environment, since it describes your machine, not the container. They get:

- the session's variables, as on the native backend (`DISPLAY`, `XAUTHORITY`, the private bus, `AGENT_DISPLAY_SESSION`, `AGENT_DISPLAY_RUN`, `AGENT_DISPLAY_CDP_URL` while a managed browser runs, the toolkit variables and the link shims), with paths inside the container
- `PATH` set to the link shims, then `/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin`
- the variables named in `session.forward_env`, by default `LANG`, `TZ` and `TERM`, with your values
- each `-e NAME=VALUE`, and `-e NAME` with your value
- what the container sets: `HOME` at your home directory's path, and from the image `LANG=C.UTF-8` (unless you forward your own) and `PLAYWRIGHT_BROWSERS_PATH=/opt/playwright`

docker exec reads the variables from an env file (`--env-file /dev/fd/3`), an unlinked temporary file it inherits, so no value shows in a process listing, and the docker client itself runs with your environment unchanged: a `-e HTTPS_PROXY=...` or `-e LD_PRELOAD=...` for the program doesn't change how docker runs. Values an env file can't hold, such as one with a newline, travel base64-encoded and `agent-display helper run` in the container restores them. [docs/environment.md](environment.md) describes the session's variables.

### Commands on the desktop

Every program the CLI or the session starts on a Docker session's desktop goes through `docker exec` and `helper run`: foreground and detached `run`, `exec`, `shell`, and the xdotool, wmctrl, xprop and xclip runs behind the input commands. The helper starts each in a process group that the display records, because killing a `docker exec` client doesn't reach the process it started. Signals that `run` and `exec` pass on, and the teardown at the end of the session, go through the helper to those groups.

Each input command therefore starts a `docker exec`, which makes it slower than on the native backend.

### Links

The helper provides the same link shims as the native backend, first in `PATH`, with `BROWSER` and `GIO_LAUNCH_DESKTOP` pointing into them. A web link or local file that a program in the container opens goes to Chromium on the session's desktop with the session's profile, which is the running managed browser when there is one. Other schemes are refused. [docs/links.md](links.md) describes the rules.

A link opened by a program on your Mac, outside the container, goes to your Mac's browser. agent-display doesn't see it.

### The managed browser

`agent-display browser` asks the helper to start the image's Chromium, `/usr/bin/chromium`, with `--remote-debugging-pipe`. `docker exec` can't pass the pipe's file descriptors, which is why the helper starts it. The helper serves the pipe on `ws://127.0.0.1:<port>/<token>/devtools/browser` with the same CDP proxy as the native backend, so Playwright and other clients on your machine connect to the URL `browser` prints, and programs in the container find it in `AGENT_DISPLAY_CDP_URL`.

`session.cdp_browser` doesn't apply, and there is no `cdp.sock`: the endpoint is only on TCP. The profile is `~/.local/state/agent-display/_profiles/<name>`, kept across sessions with the same name, as on the native backend.

### The image

The image is built on your machine, from a Dockerfile in the config directory (`~/.config/agent-display/Dockerfile`, next to `config.toml`), which agent-display writes from its built-in copy the first time it needs it. There is no registry. The image is tagged `agent-display-desktop:<first 12 hex digits of the Dockerfile's SHA-256>`, so editing the file builds a new image at the next session start, and an unchanged file is never rebuilt. The first build can take ten minutes or more, and the session's log shows its progress.

The built-in image is Debian trixie with the X stack, Chromium, Firefox ESR, xterm, Noto fonts with CJK and color emoji, Node LTS with pnpm, Python with uv, Playwright's browsers and their system libraries, git and curl, and Google Chrome on amd64 (Google publishes no Linux arm64 build). The [`image`](commands.md#image) command shows the image's state, builds it, and shows or restores the built-in Dockerfile when a new release changed it.

## Configuration

These keys apply to the Docker backend. The values are the defaults.

```toml
[session]
backend = "docker"                  # the default on macOS; "x11" on Linux
forward_env = ["LANG", "TZ", "TERM"]
cdp_base = 9222

[docker]
mounts = []                         # more directories to mount at the same path, besides HOME
grace = "1m"                        # how long the container stays after the last session ends
vnc_port_base = 5900                # display N serves VNC on 127.0.0.1:vnc_port_base+N
```

`session.size`, `max_size`, `display_base`, `max_sessions`, `human_idle` and `keep_logs` work as on the native backend. `session.browser` and `session.cdp_browser` don't apply: links and `browser` use the image's Chromium.

A mount must be an absolute directory other than `/`, without a comma or colon. On Docker Desktop it must also be under a directory shared in Settings > Resources > File sharing; `/Users` is shared by default.

## Security

The Docker backend keeps an agent's windows off your screen. Like the native backend, it is not a sandbox, and the container is not an isolation boundary: programs in it run as your uid, with your home directory mounted read-write and your machine's network.

- The VNC and CDP ports listen on `127.0.0.1`, where every local user can connect to them. The native backend uses Unix sockets in a 0700 directory instead. A VNC port is guarded only by the session's random 8-character password. VNC authentication is old and weak by today's standards (DES, 8 characters at most), and Xtigervnc runs without its blacklist, so failed attempts don't slow down the next. On a machine shared with users you don't trust, prefer the native backend on Linux.
- The CDP endpoint is guarded by a 128-bit random token in its path, new for each browser start. Across Docker's VM there is no way to check the connecting process's uid, so the token is the only guard. Requests with an `Origin` header are refused, so a web page can't use the endpoint even if it learns the port. Keep the URL out of logs and shared text: whoever has it can drive the browser, its logins included.
- The container runs with `seccomp=unconfined`. Docker's default seccomp profile refuses the user namespaces that Chromium's sandbox uses, and the alternative, `--no-sandbox`, would let a compromised renderer read your files. Without the profile, programs in the container can make system calls that Docker would otherwise block. The container has no added capabilities.
- On Linux, the user who runs the Docker backend can use the Docker daemon, which is the same as root on that machine.

### What is not caught

- Links opened by programs on your machine outside the container go to your own browser.
- A program started in the container by other means than agent-display, such as your own `docker exec`, gets neither the session's environment nor its teardown.
- With host networking a program in the container reaches every service on your machine's loopback, and on Linux every service on the host, as a program you run yourself would.

## Troubleshooting

When Docker can't run the container, the session and `doctor` say what is wrong and how to fix it. The messages:

| Message | Fix |
| --- | --- |
| docker is not installed (no docker in PATH) | Install Docker Desktop 4.34 or later, or OrbStack, on a Mac; Docker Engine on Linux. |
| the Docker daemon is not running | Start Docker Desktop or OrbStack, or on Linux `sudo systemctl start docker`. |
| you may not use the Docker daemon (permission denied on its socket) | On Linux, `sudo usermod -aG docker $USER` and log in again. |
| docker does not answer (...) | Run `docker info` and fix what it reports. |
| the Docker daemon runs windows containers | Switch Docker to Linux containers. |
| the Docker daemon's architecture is ... | The backend needs an amd64 or arm64 daemon. |
| Docker Desktop does not forward the container's ports to this machine (...) | Turn on Settings > Resources > Network > Enable host networking. It needs Docker Desktop 4.34 or later and a signed-in account. Then restart Docker Desktop. |
| OrbStack does not forward the container's ports to this machine (...) | Update OrbStack, and check that a `docker run --net=host` container is reachable on `localhost`. |
| the container's ports do not reach this machine through --net=host (...) | Use a Docker daemon on this machine that supports host networking. A remote `DOCKER_HOST` or a Docker context on another machine can't work. |
| this agent-display build has no Linux ... helper for the Docker container (a development build) | Use a release build, build with `make dist`, or set `AGENT_DISPLAY_HELPER_BINARY` to a Linux agent-display binary for the daemon's architecture. |
| the Docker container failed to start at ... (...); not trying again until ... | An earlier start failed with the error in parentheses. Fix that; changing the Dockerfile or the settings retries at once, and otherwise the next session after the time shown does. |
| building the desktop image ... failed (...) | The end of the build's output follows; the whole output is in the session's log. A Dockerfile you edited may need fixing, or [`image`](commands.md#image) can restore the built-in one. |

On Linux every fix also says that `session.backend = "x11"` runs the desktops natively instead.

The session's log, `~/.local/state/agent-display/<name>/session.log`, has the helper's messages, prefixed `from=container`. `docker logs agent-display-<uid>` shows the container's first process while the container runs.
