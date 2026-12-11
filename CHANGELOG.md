# Changelog

All notable changes to this project are documented in this file. The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/).

## [1.0.0] - 2026-12-10

Initial public release.

### Added

- macOS support. The CLI, sessions and the dashboard run natively on the Mac, and the desktops run in a Linux container with Docker Desktop 4.34 or later (host networking on) or OrbStack. Release binaries for darwin-arm64 and darwin-amd64.
- The Docker backend (`session.backend = "docker"`), the default on macOS and opt-in on Linux: one container per user with your home directory mounted at the same path, built locally from a Dockerfile in the config directory. New config keys `docker.mounts`, `docker.grace` and `docker.vnc_port_base`. See [docs/docker.md](docs/docker.md).
- `image`, which shows the state of the Docker backend's image, builds it, and shows or restores the built-in Dockerfile.
- `exec -- CMD`, which runs a command next to the desktop with its stdio and exit code, and `shell`, an interactive shell with the session's environment. `run`, `exec` and `shell` take `-e NAME[=VALUE]`; `session.forward_env` lists the variables the Docker backend passes into the container.
- `browser`, which starts the session's own Chromium and prints a tokenized CDP endpoint for Playwright, Puppeteer and chrome-devtools-mcp, shared by up to 8 clients. Programs on the desktop find it in `AGENT_DISPLAY_CDP_URL`. New config keys `session.cdp_base` and `session.cdp_browser`.
- `attach`, which shares a session with another agent: that agent's commands find the session without `-s`, and the session stays up until its owner and every `attach` process are gone.
- `wait`, which blocks until a window matching a title or class appears, gets the focus or goes away, the screen settles or changes (from when `wait` started or from a `shot` file, optionally in a region), or a program started with `run` exits. It exits 6 when `--timeout` (30 s by default) passes first.
- `ask` and `answer`. `ask` shows a question with buttons, and optionally a text field, in a banner on the session's dashboard viewer, and blocks until the person answers, declines (exit 7) or `--timeout` runs out (exit 6). The grid marks the session "Needs you", the page title starts with "Needs you", and input commands are refused with exit 3 while a question is open. `answer` answers it from the command line.
- An action log per session: every command that targets a session is recorded with its arguments, duration, exit status and the agent process behind it, along with the spans of time a person used the desktop, how each `ask` closed (answered with which choice and by whom, declined, or withdrawn), detached programs exiting, and the session starting and stopping. `actions` prints it (`--follow`, `--json`), the viewer's new Activity section shows it live, and the session writes it to `actions.log` in its log directory. `type --secret`, `clip --set` and `answer --text` record only the text's length, a person's reply to an ask is not recorded, and `-e NAME=VALUE` is recorded as `-e NAME`.
- `open --url`, which prints a dashboard link for a launcher, and `install.sh`, which installs the binary and a dashboard launcher for a browser with an app mode.
- `doctor` checks the Docker backend (the docker CLI, the daemon, the image) and, on macOS, the process table.

[1.0.0]: https://github.com/richard-cutler/agent-display/releases/tag/v1.0.0
