# The dashboard

The dashboard is a local web page that shows every running session and lets a person watch a desktop or take it over. It listens on `127.0.0.1:7390` by default.

## Lifetime

The first session starts the dashboard (`agent-display dashboard`, a hidden command). It exits `dashboard.grace` (10 seconds by default) after the last session ends.

Sessions don't depend on it. If it can't start or crashes, desktops keep working, and the next session or a reconnect starts a new one. A failed start is recorded with a backoff that all sessions share, so a taken port doesn't cost every new session a wait.

Its log is `~/.local/state/agent-display/dashboard.log`, under `$XDG_STATE_HOME` when that is set.

## Opening it

The ready line of `session` has the dashboard URL, and `agent-display open [NAME]` prints it again. `open --browser` also opens it with `xdg-open`.

`install.sh` installs a launcher, "Agent Display" in the applications menu on Linux and `~/Applications/Agent Display.app` on macOS, that opens the dashboard in a browser's app mode, a window of its own. It runs `agent-display open --url`, which prints a link to the grid without starting anything. With no session running there is no dashboard, so `--url` exits 4 and the launcher shows a notification saying so instead of opening a window. Any program can use `open --url` the same way.

## The grid

The grid has one tile per session, showing its name, owner, working directory and uptime. Up to `dashboard.max_live_tiles` tiles (6 by default) stream live, and the rest show snapshots. Tile streams never send input and don't count as viewers: a thumbnail isn't a person watching.

## The viewer

Each session has a viewer at `/#/s/<name>`. It has two input modes and three scaling modes, a full screen button with keyboard lock, a Send keys menu, the session's windows, its activity, its recent `run` commands, screenshot download and a Stop session button.

### Interact and View only

In Interact, keyboard and mouse go to the desktop. In View only the viewer sends no input.

A click, a scroll or a key press in Interact, or focusing a window from the viewer's windows list, counts as a person using the desktop. The agent's input commands then get exit 3 for the next `session.human_idle` (5 seconds by default).

Moving the mouse over the viewer with no button down doesn't count, and isn't sent to the desktop, until one of those happens. From then on pointer moves are sent and count too, until `session.human_idle` passes with no input and hovering is ignored again. So a pointer crossing the page on its way somewhere else doesn't lock the agent out. The dashboard applies this rule in its bridge, to every interactive stream. Switch the viewer to View only to watch without getting in the agent's way.

Input is shared. A person and the agent can both type at once, and only the agent's own commands back off while the person is active.

A viewer opened in a browser on the desktop it shows starts in View only by itself. In Interact, the agent's own clicks and keys on that viewer would come back as viewer input and lock the agent out. The dashboard tells by matching the browser's connection to the session's processes. If you switch such a viewer to Interact, the agent needs `--force`.

### Fit, 1:1 and Resize desktop

Fit scales the desktop to the window. 1:1 draws one desktop pixel per screen pixel and scrolls when the desktop is larger than the viewer. Scrolled to the end, the last column and row show whole, also at display scales such as 125%.

At a fractional display scale, 1:1 draws each desktop pixel as a whole number of device pixels so that it stays sharp, and the page says so. Pointer positions keep the browser's fractional coordinates, so every desktop pixel can be reached at scales such as 125% and 150%.

Resize desktop changes the desktop's size to match the window, between 320x200 and `session.max_size`. It needs Interact, and it is never saved as a preference: a new viewer starts in Fit or 1:1.

### Restoring the size

When the last viewer in Resize desktop closes, the dashboard puts the desktop back to its size from before, unless something else changed the size since. That also holds when the dashboard was restarted in between: the pending restore is kept in the runtime directory, and the next dashboard runs it once no viewer has come back within 10 seconds.

While an agent's input command holds the desktop, the dashboard tries again later, with a backoff of up to 30 seconds. Until the restore is done, `GET /api/sessions/{name}` carries the header `X-Agent-Display-Restore-Size: WxH` with the size it will put back, and the viewer names that size in its Resize desktop note.

An agent can also set the size itself with `agent-display resize WxH`.

## Questions from the agent

An agent that needs a person runs [`agent-display ask`](commands.md#ask), for a login, a CAPTCHA or a decision. While the ask is open the session's grid tile shows a "Needs you" badge and the page title starts with "Needs you", as in `Needs you: agent-display (3)` (`Needs you (2):` when two sessions wait), so a background tab shows it too.

The viewer shows the question in a banner above the desktop: who asked (the agent process, with its pid), how long ago, the message as plain text with its line breaks, and a button for each choice the agent offered plus Decline. An ask with a text field gets a reply box, where Enter sends the first choice. The desktop below stays usable, so you can do what the agent asked and then answer.

Answering isn't input. It doesn't count as a person using the desktop, and works in View only. While the ask is open the agent's input commands are refused with exit 3, so its own clicks and keys can't get in your way.

The [Activity](#activity) section logs an answer from the banner as yours. The dashboard can't see who clicked, so it counts any answer that reaches its API as a person's, including one a local program sends from outside the session; [token mode](#token-mode) limits that to programs with the token or a browser session cookie. An answer from one of the session's own processes, such as a browser the agent started on the desktop, is refused with 403 (on Linux; macOS can't tell). A program that has to answer for you uses [`agent-display answer`](commands.md#answer), which is logged as that program.

When the question was already answered in another window, or the agent stopped waiting, the answer is refused with 409 and the banner says "This question is no longer open". The banner goes away when the ask closes, however it closed, and the [Activity](#activity) section records how. A reply typed into the text field goes to the agent and is kept out of the action log.

## Clipboard

The interactive viewer syncs text both ways while its tab has focus. The desktop's clipboard reaches your browser's clipboard only from the session open in the interactive viewer, never from grid tiles or View only streams.

Sync is text only. Text from the browser reaches the desktop with Windows line endings turned into `\n`. Text of 1 MiB or more copied in the browser isn't sent, and the clipboard status says "Clipboard too large to send".

### The permission prompt

Chrome asks for clipboard permission the first time a viewer page gets focus. Until you answer, the prompt takes the clicks meant for the desktop. Allow it and carry on, or block it, which leaves the clipboard sync off.

While Chrome is still asking, the status says "Waiting for clipboard permission" and the viewer tries again when you answer. It shows "Clipboard permission denied; use the box below" only once the permission is denied, or in a browser with no clipboard permission to query (Firefox). The box is a paste field and a pane with the desktop's clipboard and a Copy button.

## Stream limits

Each tab gets its events over a WebSocket, so any number of dashboard tabs work at once. Plain HTTP event streams would run into the browser's limit of six connections per host.

The dashboard serves at most 64 viewer streams, of which grid tiles may hold 48, and 256 event streams. Past a limit the page says the dashboard is full and retries. Grid snapshots are fetched at most two at a time per browser profile, and hidden tabs fetch none.

## Request checks

The dashboard listens on loopback with no login by default. It checks the `Host` header against DNS rebinding, requires a same-origin `Origin` on every POST and WebSocket, and serves a strict Content-Security-Policy.

Any local process running as any user can still connect to the port. Turn on token mode if that matters on your machine.

## Token mode

Token mode is `dashboard.token = true` in the config file. The dashboard then requires a secret token, and a non-loopback listen address requires token mode.

On first start in token mode the dashboard creates `~/.config/agent-display/token` (mode 0600). `agent-display open` prints the dashboard URL with the token in its fragment. The page trades the token for an HttpOnly, SameSite=Strict cookie named `agent_display_token_<port>` and removes it from the address bar.

The port in the cookie's name keeps dashboards on different ports apart. Browsers scope cookies by host and not by port, though, so the browser also sends the cookie to every other server on that host. For a dashboard on 127.0.0.1 that is any other local web server.

### One-time links from `open --browser` and `open --url`

`open --browser` hands `xdg-open` a one-time link (`/api/open?n=NONCE`) in place of the token URL, so the token never shows in a process list. `open --url` prints the same kind of link, so the launcher passes the browser a nonce rather than the token. The dashboard accepts the nonce once, within 30 seconds, gives that browser a session cookie of its own (`agent_display_session_<port>`) and opens the viewer.

That cookie is not the token. It stops working after 7 days or when the dashboard restarts, and the page then asks for a new link. A viewer that was refused keeps trying every few seconds, so it comes back once the browser has a valid cookie again.

The nonce is in the argv of `xdg-open` and the browser, where every local user can read it. Until the dashboard sees the link, another local user who reads the nonce and asks the dashboard first gets a browser session for this dashboard, and your own browser gets "the link has expired". The token itself never leaves the 0600 token file and the URL `open` prints.

## Remote access

To reach the dashboard from another machine, set these in the config file:

```toml
[dashboard]
listen = "0.0.0.0:7390"        # or one address of the machine
token = true
allowed_hosts = ["devbox"]     # the name you type in the browser, without the port
```

The dashboard answers 403 to any `Host` header that is not `127.0.0.1`, `localhost`, `[::1]` or in `allowed_hosts`. A reverse proxy in front of it must pass the `Host` header through unchanged, and that name must be in `allowed_hosts` too.

The dashboard serves plain HTTP. Clipboard sync in the browser needs localhost or HTTPS, so over plain HTTP from another machine the viewer falls back to its paste box.

## Recent runs

The viewer lists a session's recent `run` commands, foreground and detached. A detached program shows its exit status when it ends. A foreground `run` execs its command, so the session isn't its parent and can't read its exit status: the dashboard shows only "ended". The exit status goes to whoever ran the command.

## Activity

The Activity section of the viewer's side panel shows the session's [action log](commands.md#the-action-log), newest first: the agents' commands with their arguments, duration, the agent process that ran them and, for a failure, the exit status and the first line of the error; the spans of time a person used the desktop; questions from the agent and how they closed (the choice a person made, a decline, or a withdrawal; an answer sent with the `answer` command instead of the banner is an agent entry that says it answered for the person, with the process that sent it); and the session's own events (started, stopping, a detached program that exited). Failed entries have a red mark on their left edge. New entries appear at the top as they happen, and the list keeps the newest 500.

The Activity button in the panel's toolbar shows and hides the section, and the viewer remembers the choice like its scaling. The log is fetched when the section is first shown, and again after the page's event stream reconnects, since entries sent while it was down are lost. Once a session ends, the list the viewer already has stays on screen.

## Compared with a remote desktop tool

The viewer is noVNC over RFB, so it is slower than a tool that encodes video, such as Chrome Remote Desktop. A busy 4K desktop drew about 19 frames a second in a test with a software-rendered browser, and fast animation looks choppy. There is no audio and no file transfer.
