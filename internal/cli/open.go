package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"

	"github.com/richard-cutler/agent-display/internal/config"
	"github.com/richard-cutler/agent-display/internal/proto"
)

// cmdOpen is `open [NAME] [--browser | --url]`: print the session's dashboard
// URL (proto.DashboardURL with dashboard.listen and, in token mode, the
// token from config.ReadToken). --browser also runs xdg-open with the
// caller's real environment (not the session's). In token mode xdg-open
// gets a one-time nonce URL instead (openNonceURL), so the token never
// appears in a process's argv. --url is openLauncherURL.
func cmdOpen(a *app, args []string) error {
	f := a.flags("open", "[NAME] [--browser | --url] [-s NAME]")
	var name string
	var browser, launcher bool
	f.session(&name)
	f.BoolVar(&browser, "browser", false, "open the URL with xdg-open: on the real desktop, or in the session's browser when run from a program on a session")
	f.BoolVar(&launcher, "url", false, "print only a link for a launcher to open: the grid, or NAME's viewer; a one-time link in token mode")
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if err := f.nargs(pos, 0, 1); err != nil {
		return err
	}
	if browser && launcher {
		return usageErrorf("open: --browser and --url can't be used together")
	}
	if len(pos) == 1 {
		if name != "" && name != pos[0] {
			return usageErrorf("open: NAME %q and --session %q disagree", pos[0], name)
		}
		name = pos[0]
	}
	if launcher {
		return openLauncherURL(a, name)
	}
	s, err := findSession(a, name)
	if err != nil {
		return err
	}
	c, err := a.config()
	if err != nil {
		return err
	}
	var token string
	if c.Dashboard.Token {
		p, err := a.paths()
		if err != nil {
			return err
		}
		token, err = config.ReadToken(p.TokenFile())
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("open: dashboard.token is on but %s doesn't exist yet; the dashboard creates it when it starts", p.TokenFile())
		}
		if err != nil {
			return fmt.Errorf("open: %w", err)
		}
	}
	link, err := proto.DashboardURL(c.Dashboard.Listen, s.Name, token)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintln(a.stdout, link); err != nil {
		return err
	}
	if browser {
		target := link
		if token != "" {
			// Every local user can read a process's argv, so xdg-open
			// gets a nonce the dashboard trades for the token cookie.
			p, err := a.paths()
			if err != nil {
				return err
			}
			if target, err = openNonceURL(p.Runtime, c.Dashboard.Listen, s.Name); err != nil {
				return fmt.Errorf("open: %w", err)
			}
		}
		if err := openBrowser(a.ctx, a.environ, target); err != nil {
			return fmt.Errorf("open: xdg-open: %w", err)
		}
	}
	return nil
}

// errDashboardDown is what open --url reports with no session running.
var errDashboardDown = &proto.ExitError{Code: proto.ExitNoSession,
	Err: errors.New("no sessions are running, so the dashboard isn't either; start one with agent-display session")}

// openLauncherURL is `open --url [NAME]`: print the link a desktop
// launcher hands to a browser, and nothing else. Without NAME it is the
// grid, and any live session will do, since the launcher runs outside
// every session's process tree; with NAME it is that session's viewer.
// It never starts the dashboard, which runs only while a session does,
// so with no session (or no session NAME) it fails with ExitNoSession.
// In token mode it prints a one-time nonce link (openNonceURL) in place
// of the token, because the launcher passes it on in a browser's argv.
func openLauncherURL(a *app, name string) error {
	p, err := a.paths()
	if err != nil {
		return err
	}
	if name != "" {
		s, err := findSession(a, name)
		if err != nil {
			return err
		}
		name = s.Name
	} else {
		live, err := liveSessions(p)
		if err != nil {
			return err
		}
		if len(live) == 0 {
			return errDashboardDown
		}
	}
	c, err := a.config()
	if err != nil {
		return err
	}
	var link string
	if c.Dashboard.Token {
		link, err = openNonceURL(p.Runtime, c.Dashboard.Listen, name)
		if err != nil {
			return fmt.Errorf("open: %w", err)
		}
	} else if link, err = proto.DashboardURL(c.Dashboard.Listen, name, ""); err != nil {
		return err
	}
	_, err = fmt.Fprintln(a.stdout, link)
	return err
}

// openNonceURL writes a one-time nonce (config.WriteNonce) and returns
// http://LISTEN/api/open?n=NONCE&to=/%23/s/NAME, or to=/ for the grid
// when name is "". The dashboard accepts the nonce once, within
// config.NonceMaxAge, sets a browser session cookie and redirects there.
func openNonceURL(runtime, listen, name string) (string, error) {
	base, err := proto.DashboardBase(listen)
	if err != nil {
		return "", err
	}
	n, err := config.WriteNonce(runtime)
	if err != nil {
		return "", err
	}
	to := "/"
	if name != "" {
		to = "/#/s/" + name
	}
	q := url.Values{"n": {n}, "to": {to}}
	return base + "api/open?" + q.Encode(), nil
}
