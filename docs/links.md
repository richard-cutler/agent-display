# Links that programs open

A program that opens a link would normally read your `mimeapps.list` and start your browser, which hands the URL to the browser on your real desktop. On a session's desktop the routes below reach the hidden `agent-display open-url` command instead. It opens the link on the session's desktop or refuses it.

The session installs link shims for this: small scripts named like the usual openers, in a directory of their own. `run` and `env` put that directory first in PATH and point `BROWSER`, `GIO_LAUNCH_DESKTOP` and `XDG_DATA_DIRS` at it ([docs/environment.md](environment.md) lists the variables). Every shim runs `open-url` and decides nothing itself.

## Routes that are caught

### Openers found through PATH, and `$BROWSER`

The session puts shims named `xdg-open`, `x-www-browser`, `www-browser`, `sensible-browser`, `gnome-open`, `gnome-www-browser` and `gio` first in PATH and points `BROWSER` at the `xdg-open` shim. That covers Python's `webbrowser`, `vite --open`, `gh auth login --web` and other tools that use any of them.

### The desktops' own openers

Copies of `xdg-open` run a desktop's own opener when a program on the session's desktop sets KDE, Xfce, LXQt, LXDE, Deepin, MATE or Enlightenment variables itself. The session has shims for those too: `kde-open`, `kde-open5`, `kde-open6`, `kfmclient`, `exo-open`, `qtxdg-mat`, `enlightenment_open`, `dde-open`, `pcmanfm`, `pcmanfm-qt`, `mate-open` and `gvfs-open`. Each opens its link and file arguments like `xdg-open`.

Some of them take only certain forms, and other forms exit 3:

- `kfmclient` takes `exec`, `openURL` and `newTab` with a URL.
- `qtxdg-mat` takes `open`. `qtxdg-mat mimetype FILE` and `qtxdg-mat defapp TYPE`, which `xdg-mime` asks under LXQt, run the real `qtxdg-mat` and exit 3 without one.
- `exo-open --launch` takes only `WebBrowser` with a URL.
- `pcmanfm -p PROFILE`, `exo-open --working-directory DIR` and `kde-open --noninteractive` are accepted. Other options are refused.
- `pcmanfm` without a file or link runs the real `pcmanfm` on the session's desktop.

The checks `xdg-open` makes that an opener is installed (`pcmanfm --help`, `exo-open --help`, `dde-open -version` and the like) are answered by the shim itself with exit 0.

`open-url` runs the real `xdg-mime` with the session's desktop variables, so a program that sets `XDG_CURRENT_DESKTOP` itself doesn't change which app a file opens in.

### GLib's own launches

`gtk_show_uri`, `g_app_info_launch_default_for_uri`, `/usr/bin/gio open` and starting a desktop file through GLib all go through GLib's launcher. `GIO_LAUNCH_DESKTOP` points GLib at a launcher shim, which gets every launch with the command line GLib built and the desktop file it came from. In front of a `Terminal=true` app the shim accepts only a terminal emulator with `-e`, `-x` or `--`, or `xdg-terminal-exec`.

### Copies of `xdg-open` run by absolute path

A program that runs `/usr/bin/xdg-open`, or the copy bundled with Node's `open` package, skips the shims in PATH. Such a copy is still caught, also when the caller exported desktop variables, since `run` replaces or removes those. It asks `xdg-mime query default` for the handler, and `xdg-mime` is the session's shim.

The shim never names a desktop file that would lead to your real one. For a browser, or a handler whose desktop file it can't read, it names the session's `agent-display-open.desktop`, which runs the `xdg-open` shim. For any other handler it names a desktop file the session wrote in a directory first in `XDG_DATA_DIRS`, with a command that hands the arguments to `open-url` for that handler. That file has an id of its own, `agent-display-as-<id>`, which no real file has, so it is found even when your file is in `~/.local/share/applications`.

### Desktop files the session writes at start

For each handler your mime lists name (at most 512), the session writes a desktop file with the real id, name, icon and MIME types and a command that runs `open-url`. Programs that read the lists and look the id up in `XDG_DATA_DIRS` find that file. When the session can't write them it logs a warning in `session.log` and starts anyway.

## What `open-url` does with a link

### Other schemes

A link the caller supplies with a scheme other than http, https and `file:` (`mailto:`, `slack:`, `org-protocol:`, `zoommtg:`, `vscode:` and so on) refuses the whole call with one line on stderr, and nothing starts. So do options such as `--help`, and every link once the session has ended.

Arguments fixed in a launched app's own desktop file (`Exec=steam steam://rungameid/570`) are that app's business and are passed to it unchanged.

### Web links

http and https URLs open in a browser on the session's desktop with a private profile. Later links go to the same browser. One call opens at most 16 links.

The profile is `$XDG_STATE_HOME/agent-display/<name>/browser-profile` (`~/.local/state/...` by default) and is removed when the session ends. A browser installed as a snap can't write hidden directories in your home, so its profile is `~/snap/<snap>/common/agent-display/<name>`. That location follows snapd's rules and is tested with fake files only. It has not been tried with a real snap.

### Local files

A local file is a path, made absolute first, or a `file:` URL on this machine. One rule applies on every route.

The app is the file's default app, which `open-url` asks the real `xdg-mime` for. On a GLib launch of a particular app, and through the session's desktop files, it is that app.

When the app is a web browser, or there is none, the file opens in the session's browser if, after following symlinks, it is a regular file ending in `.html`, `.htm`, `.xhtml`, `.pdf` or `.svg` (in any case). Otherwise it is refused. A `file:` URL keeps its query and fragment in the browser.

Any other app runs its own command line from its desktop file, on the session's desktop, with the file. An editor asked to open `notes.txt` opens it there. Started with no files (from a launcher or file manager), such an app starts on the session's desktop too.

`x-www-browser`, `www-browser`, `sensible-browser` and `gnome-www-browser` are browsers, so they open only web links and the document types above.

### What counts as a browser

An app counts as a web browser when its desktop file's `MimeType` has `x-scheme-handler/http`, `x-scheme-handler/https`, `text/html` or `application/xhtml+xml`, or when its command runs a browser agent-display knows by name or Flatpak id. The command is also recognised behind `env` and the other wrappers `run` looks through, as the first command of a `sh -c` string (after variable assignments, `exec` and `cd DIR &&`), behind `flatpak run` and as `/snap/bin/NAME`.

A browser's own command is never run. Started with no arguments, it starts the session's browser with its private profile.

### `gio launch`

`gio launch APP.desktop FILE` doesn't tell the launcher which desktop file it starts, so it is treated as an unknown app: web links and the document types above open in the session's browser, and anything else is refused.

## Refusals and exit status

`open-url` exits 3 when it refuses. A third-party opener that ran it can still exit 0: `/usr/bin/xdg-open` ignores its handler's status, and Node's `open`, Python's `webbrowser.open`, GLib's launch calls and `gio launch` report success.

The refusal is on stderr, in a line starting with `agent-display:`. To check what opened, look with `shot` or `windows`.

## The session's browser

The browser is `session.browser` when set, else the first of `google-chrome`, `google-chrome-stable`, `chromium`, `chromium-browser`, `firefox` and `firefox-esr` in `/usr/local/bin`, `/usr/bin` or `/bin`. Without a browser every link is refused. `doctor` says which browser links open in.

Chrome and Chromium always get `--no-first-run --no-default-browser-check`, and the built-in command line adds `--user-data-dir=<profile>`. Firefox gets `--profile <profile> --no-remote` and a `user.js` that turns off its default-browser check. With `--no-remote`, a second link is refused while Firefox runs: it can't be opened in the running copy.

A `session.browser` without `{profile}` runs the browser with its own default profile. `open-url` warns about it each time and `doctor` does too.

When the browser exits with an error within about a second, `open-url` says so, names its log and exits 1.

A program that `open-url` started and that opens links again (a `session.browser` script that runs `xdg-open`, say) could loop. `open-url` counts the depth in `AGENT_DISPLAY_OPENING` and refuses three levels deep.

## Your default applications

Your default applications live in your real `~/.config/mimeapps.list`. Programs on a session's desktop are kept from changing them on these routes only: the shims refuse `xdg-settings set`, `xdg-mime default`, `xdg-mime install`, `xdg-mime uninstall` and `gio mime TYPE HANDLER` with exit 3, and run the real tools for queries.

A program that calls GLib's `g_app_info_set_as_default_for_type` (or the other set-as-default calls), or writes `mimeapps.list` itself, can still change your defaults. The browser `open-url` starts has its default-browser prompts turned off.

On a session's desktop, `xdg-settings get default-web-browser` and `xdg-mime query default` for web types print `agent-display-open.desktop`, and `xdg-settings check` says no for your real browser.

## After a session ends

The shim scripts name the session they belong to, and they stay after the session ends. A shell that put them in PATH with `env` gets "session NAME has ended" where it would otherwise find your real opener, also while a new session of the same name runs.

A session start removes such directories a day after their session ended, and beyond the newest 50. After that, such a shell finds the real `xdg-open` again.

A new session of the same name gets the same display number and Xauthority path, so the old shell's `DISPLAY` and `XAUTHORITY` reach the new session's desktop. Run `env` again after a new session starts.

## How a handler's command line is built

`open-url` reads an `Exec` line by the desktop entry specification's quoting: double quotes, and backslash escapes inside them. A desktop file that needs the shell quoting GLib also accepts (single quotes, a backslash outside double quotes) gets those characters literally and usually fails to match, so it is refused. So is a desktop file whose `Exec` is not UTF-8 or has more than one file or URL code. An `Exec` with no file or URL code gets the file at the end, as GLib and `xdg-open` do.

A file name or URL the caller supplies is one argument of the program, alone or joined to plain text (`--file=%f`). It is never a shell's command string, never inside one, and never one of a shell's options. A launch where it would be is refused with exit 3, naming the desktop file, before anything starts.

`open-url` checks this on the command line it is about to run, with the field codes expanded. Every word named like a shell is read as that shell reads its options, at any position and behind any wrapper, known or unknown. A field code that expands to nothing or to an option (`sh %d -c %f`, or `sh %c %f` with the name `-c`) is caught that way too.

The names read as shells are `sh`, `bash`, `dash`, `zsh`, the ksh family and the other POSIX shells, `fish`, `csh`, `busybox` and the like. A version or `-static` after the name counts too, as in `bash5`, `zsh-5.9` or `bash-static`, and so does the shell that `flatpak run --command` names.

A shell gets a file in one of two ways: as its script (`sh %f`), or as an argument after its `-c` string. In `sh -c "app %f"` (also behind `env`, `nice` and the other wrappers) a code standing alone as a word becomes `"$1"`, or `"$@"` for `%F` and `%U`, and the files follow the string as the shell's arguments. A shell or `eval` inside that string given the file as code is refused.

A code in a wrapper's arguments or under `env -S` is refused. So is a code inside a longer argument that holds a blank, a quote, a backslash, a backtick or one of `|&;<>()$*?[]{}!#~`, whatever the program, since an unknown wrapper or an interpreter may run it as code (`script -c "app %f"`, `python3 -c "run('%f')"`).

A handler whose program is itself an opener (`xdg-open`, `kde-open` and the like) is refused, also when it is the first command of a `sh -c` string. One named like a shim (`pcmanfm`) runs the real program, also there.

A `Terminal=true` handler runs in `xdg-terminal-exec`, `x-terminal-emulator` or `xterm`, and is refused when none is installed.

## What is not caught

These can still open a link on your real desktop or start one of your handlers.

- A program that starts a browser or handler by absolute path itself. `google-chrome URL` with your default profile hands the URL to the Chrome on your desktop. So does a program that reads `mimeapps.list` and starts the handler it names (KDE's KIO, for one).
- An app with a single-instance mechanism (an unrecognised browser, VS Code, other Electron apps) that is the default for a file type. It passes the file to its already-running copy on your real desktop. For VS Code `open-url` prints the same warning as `run`. A browser started through `distrobox enter`, `toolbox run`, an AppImage or another wrapper agent-display doesn't know is unrecognised.
- A handler lookup through a copy of `xdg-mime` run by absolute path, or by a program that reads the mime lists itself, that ends at a desktop file in `~/.local/share/applications`, or at one the session wrote no desktop file for (past 512, past its 2 second budget at start, or added after the session started).
- A local file whose type has no handler in the mime lists, opened through a copy of `xdg-open` run by absolute path. Its generic path then tries `run-mailcap` (`/etc/mailcap`, `~/.mailcap`) and `mimeopen`, and a mailcap entry that runs a browser by absolute path reaches the real desktop.
- A program that clears its environment or sets its own PATH, `BROWSER`, `GIO_LAUNCH_DESKTOP` or `XDG_DATA_DIRS`.
- A handler whose own code reads the file name as code: `sh -c "eval %f"`, bash arithmetic such as `(( %f ))`, or a program or script that hands its argument to a shell or an interpreter. The name reaches it as one argument, and what the handler does with it is up to the handler.
- A shell installed or linked under a name `open-url` doesn't know as a shell (a link to bash named `mysh`, say). Its arguments are read as any program's, so `mysh -c %f` runs the file name as code.
- A non-browser app that runs for a local file and passes it somewhere else itself, such as a wrapper that runs the real program through `incus exec` or on another display. agent-display runs it on the session's desktop and can't see what it does next.
- A shell that put a session's shims in PATH with `env`, once a later session start has removed that shim directory.
- On WSL, a copy of `xdg-open` run by a program that sets `XDG_CURRENT_DESKTOP` empty hands the link to `explorer.exe` on Windows.
- A runtime directory whose path has a character outside `A-Z a-z 0-9 / . _ + -` (a space, say). The session's desktop files and `BROWSER` then name the shims by bare name, since copies of `xdg-open` split commands on spaces. A program that runs with a PATH of its own without the shim directory falls through to the next data directory, where it finds your real desktop file.

D-Bus-activated handlers, and GTK through the desktop portal (`GTK_USE_PORTAL=1`, or a Flatpak), fail without opening anything, since the session's private bus has no portal or services.

## How this is tested

An integration test in `internal/cli` runs each route above with web links, other schemes, local files, symlinks and options against fake handlers and fake desktop openers that record when they run. It runs in the test image only (`make integration`). The snap profile location and snap detection are tested with fake files, as noted under [Web links](#web-links).
