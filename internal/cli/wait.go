package cli

// wait: block until something happens on the session's desktop, so an
// agent doesn't have to sleep and poll with screenshots. It reads only
// (the windows and info ops, the VNC socket), so it takes no input lock
// and works while a person uses the desktop.

import (
	"errors"
	"flag"
	"fmt"
	"image"
	"image/png"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/richard-cutler/agent-display/internal/ctl"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/rfb"
)

// Wait conditions (waitSpec.kind and the JSON "condition").
const (
	waitWindow = "window"
	waitSettle = "settle"
	waitChange = "change"
	waitExit   = "exit"
)

// Defaults and timing of wait.
var (
	// waitPoll is how often the window and exit conditions ask the
	// session.
	waitPoll = 200 * time.Millisecond
	// defaultWaitTimeout is --timeout's default.
	defaultWaitTimeout = 30 * time.Second
)

// DefaultMinPixels is --min-pixels' default: an update that changes
// fewer pixels doesn't count for --settle, nor a smaller difference for
// --change. Measured blinks per update (TestCaretBlinkPixels): an xterm
// block caret is 78 pixels with the default font, 162 with DejaVu Sans
// Mono 11, 253 at 14 and 406 at 18; a Chromium text field's caret at
// 16px is 17. A window opening, a page loading or a line of output
// changes thousands.
const DefaultMinPixels = 500

const waitUsage = "(--window REGEX | --class REGEX | --settle DUR | --change | --exit PID) [--timeout DUR] [--json] [-s NAME]"

// waitSpec is a parsed wait command line.
type waitSpec struct {
	kind    string
	timeout time.Duration
	json    bool

	// --window, --class and their modifiers.
	title, class       *regexp.Regexp
	titleSrc, classSrc string
	active, gone, raw  bool

	// --settle and --change.
	settle    time.Duration
	from      string
	region    image.Rectangle
	hasRegion bool
	minPixels int

	// --exit.
	pid int
}

// regionFlag parses --region X,Y,W,H.
type regionFlag struct {
	r   image.Rectangle
	set bool
}

func (f *regionFlag) String() string {
	if !f.set {
		return ""
	}
	return fmt.Sprintf("%d,%d,%d,%d", f.r.Min.X, f.r.Min.Y, f.r.Dx(), f.r.Dy())
}

func (f *regionFlag) Set(v string) error {
	parts := strings.Split(v, ",")
	if len(parts) != 4 {
		return errors.New("must be X,Y,W,H")
	}
	var n [4]int
	for i, p := range parts {
		x, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil {
			return errors.New("must be X,Y,W,H in whole pixels")
		}
		n[i] = x
	}
	if n[0] < 0 || n[1] < 0 || n[2] < 1 || n[3] < 1 {
		return errors.New("X and Y must not be negative and W and H must be at least 1")
	}
	if n[2] > proto.MaxScreen || n[3] > proto.MaxScreen || n[0] > proto.MaxScreen || n[1] > proto.MaxScreen {
		return fmt.Errorf("values must be at most %d", proto.MaxScreen)
	}
	f.r, f.set = image.Rect(n[0], n[1], n[0]+n[2], n[1]+n[3]), true
	return nil
}

// parseWait parses wait's command line and checks that it names exactly
// one condition with only the options that condition takes.
func parseWait(a *app, args []string) (waitSpec, string, error) {
	f := a.flags("wait", waitUsage)
	f.note = "Waits for exactly one condition. --active, --gone and --raw go with --window and --class; --region and\n--min-pixels with --settle and --change; --from with --change. Exit 6 when --timeout passes first."
	var name, window, class string
	var settle time.Duration
	var change bool
	var region regionFlag
	spec := waitSpec{timeout: defaultWaitTimeout, minPixels: DefaultMinPixels}
	f.session(&name)
	f.DurationVar(&spec.timeout, "timeout", defaultWaitTimeout, "give up after `DUR` (Go syntax: 500ms, 30s, 2m); 0 waits forever")
	f.BoolVar(&spec.json, "json", false, "print JSON")
	f.StringVar(&window, "window", "", "wait for a window whose title matches `REGEX` (Go RE2; (?i) ignores case)")
	f.StringVar(&class, "class", "", "wait for a window whose class (instance.Class) matches `REGEX`")
	f.BoolVar(&spec.active, "active", false, "the matching window must be the focused one")
	f.BoolVar(&spec.gone, "gone", false, "wait until no window matches")
	f.BoolVar(&spec.raw, "raw", false, "print titles and classes without a fence")
	f.DurationVar(&settle, "settle", 0, "wait until the screen has not changed for `DUR`")
	f.BoolVar(&change, "change", false, "wait until the screen differs from when wait started")
	f.StringVar(&spec.from, "from", "", "with --change: compare with `FILE`, a full-size PNG from shot -o")
	f.Var(&region, "region", "with --settle or --change: look only at the rectangle `X,Y,W,H`")
	f.IntVar(&spec.minPixels, "min-pixels", DefaultMinPixels, "with --settle or --change: ignore changes of fewer than `N` pixels")
	f.IntVar(&spec.pid, "exit", 0, "wait until the session's program `PID` (from run --detach, or a foreground run) exits")
	pos, err := f.parse(args)
	if err != nil {
		return spec, "", err
	}
	if err := f.nargs(pos, 0, 0); err != nil {
		return spec, "", err
	}
	given := map[string]bool{}
	f.Visit(func(fl *flag.Flag) { given[fl.Name] = true })
	var kinds []string
	if given["window"] || given["class"] {
		kinds = append(kinds, waitWindow)
	}
	if given["settle"] {
		kinds = append(kinds, waitSettle)
	}
	if change {
		kinds = append(kinds, waitChange)
	}
	if given["exit"] {
		kinds = append(kinds, waitExit)
	}
	if len(kinds) != 1 {
		return spec, "", usageErrorf("wait: give exactly one condition: --window or --class, --settle, --change or --exit (usage: agent-display wait %s)", waitUsage)
	}
	spec.kind = kinds[0]
	only := func(opts []string, kinds ...string) error {
		for _, o := range opts {
			if given[o] && !slices.Contains(kinds, spec.kind) {
				return usageErrorf("wait: --%s goes with %s", o, waitConditionNames(kinds))
			}
		}
		return nil
	}
	if err := only([]string{"active", "gone", "raw"}, waitWindow); err != nil {
		return spec, "", err
	}
	if err := only([]string{"region", "min-pixels"}, waitSettle, waitChange); err != nil {
		return spec, "", err
	}
	if err := only([]string{"from"}, waitChange); err != nil {
		return spec, "", err
	}
	if spec.timeout < 0 {
		return spec, "", usageErrorf("wait: --timeout must not be negative (0 waits forever)")
	}
	switch spec.kind {
	case waitWindow:
		if given["window"] {
			if spec.title, err = regexp.Compile(window); err != nil {
				return spec, "", usageErrorf("wait: --window: %v", err)
			}
			spec.titleSrc = window
		}
		if given["class"] {
			if spec.class, err = regexp.Compile(class); err != nil {
				return spec, "", usageErrorf("wait: --class: %v", err)
			}
			spec.classSrc = class
		}
	case waitSettle:
		if settle <= 0 {
			return spec, "", usageErrorf("wait: --settle needs a duration above 0, such as 500ms or 2s")
		}
		spec.settle = settle
	case waitChange:
		if given["from"] && spec.from == "" {
			return spec, "", usageErrorf("wait: --from needs a file name")
		}
	case waitExit:
		if spec.pid <= 0 {
			return spec, "", usageErrorf("wait: --exit needs a pid above 0")
		}
	}
	if spec.minPixels < 1 {
		return spec, "", usageErrorf("wait: --min-pixels must be at least 1")
	}
	spec.region, spec.hasRegion = region.r, region.set
	if r := spec.region; spec.hasRegion && r.Dx()*r.Dy() < spec.minPixels {
		return spec, "", usageErrorf("wait: --region %d,%d,%d,%d has %d pixels, fewer than --min-pixels %d, so no change in it would count; give --min-pixels %d or less", r.Min.X, r.Min.Y, r.Dx(), r.Dy(), r.Dx()*r.Dy(), spec.minPixels, r.Dx()*r.Dy())
	}
	return spec, name, nil
}

// waitConditionNames names the condition flags of kinds for a message.
func waitConditionNames(kinds []string) string {
	names := make([]string, len(kinds))
	for i, k := range kinds {
		names[i] = "--" + k
		if k == waitWindow {
			names[i] = "--window or --class"
		}
	}
	return strings.Join(names, " or ")
}

// describe says what the spec waits for, for messages.
func (s waitSpec) describe() string {
	switch s.kind {
	case waitWindow:
		var parts []string
		if s.title != nil {
			parts = append(parts, fmt.Sprintf("title matching %q", s.titleSrc))
		}
		if s.class != nil {
			parts = append(parts, fmt.Sprintf("class matching %q", s.classSrc))
		}
		w := "a window with " + strings.Join(parts, " and ")
		if s.active {
			w = "the focused window to have " + strings.Join(parts, " and ")
		}
		if s.gone {
			if s.active {
				return "the focused window to stop having " + strings.Join(parts, " and ")
			}
			return "no window with " + strings.Join(parts, " and ")
		}
		return w
	case waitSettle:
		return fmt.Sprintf("the screen to stay unchanged for %v", s.settle)
	case waitChange:
		if s.from != "" {
			return "the screen to differ from " + s.from
		}
		return "the screen to change"
	case waitExit:
		return fmt.Sprintf("pid %d to exit", s.pid)
	}
	return s.kind
}

// matches returns the windows the spec's window condition matches.
func (s waitSpec) matches(ws []proto.Window) []proto.Window {
	out := []proto.Window{}
	for _, w := range ws {
		if s.title != nil && !s.title.MatchString(w.Title) {
			continue
		}
		if s.class != nil && !s.class.MatchString(w.Class) {
			continue
		}
		if s.active && !w.Focused {
			continue
		}
		out = append(out, w)
	}
	return out
}

// waitHead starts every wait --json object.
type waitHead struct {
	Condition string `json:"condition"`
	WaitedMS  int64  `json:"waited_ms"`
	TimedOut  bool   `json:"timed_out"`
}

// waitWindowJSON is the --window result: the matching windows, or on a
// timeout without --gone every window of the session.
type waitWindowJSON struct {
	waitHead
	Windows []proto.Window `json:"windows"`
}

// waitSettleJSON is the --settle result: how long the screen had been
// unchanged when wait returned.
type waitSettleJSON struct {
	waitHead
	QuietMS int64 `json:"quiet_ms"`
}

// waitChangeJSON is the --change result: the pixels that differ from
// the baseline (the most seen, on a timeout), and whether the desktop
// was resized.
type waitChangeJSON struct {
	waitHead
	ChangedPixels int  `json:"changed_pixels"`
	Resized       bool `json:"resized"`
}

// waitExitJSON is the --exit result. ExitCode is null for a program
// killed by a signal and for a foreground run, whose status the session
// can't know; Exited is false on a timeout.
type waitExitJSON struct {
	waitHead
	PID      int    `json:"pid"`
	Exited   bool   `json:"exited"`
	ExitCode *int   `json:"exit_code"`
	Signal   string `json:"signal,omitempty"`
}

// timeoutError is wait's exit 6.
func timeoutError(format string, args ...any) error {
	return &proto.ExitError{Code: proto.ExitTimeout, Err: fmt.Errorf(format, args...)}
}

// cmdWait is `wait [--timeout DUR] [--json] [-s NAME] CONDITION`.
func cmdWait(a *app, args []string) error {
	spec, name, err := parseWait(a, args)
	if err != nil {
		return err
	}
	t, _, err := controlTarget(a, name)
	if err != nil {
		return err
	}
	w := &waiter{a: a, t: t, spec: spec, start: time.Now()}
	if spec.timeout > 0 {
		tm := time.NewTimer(spec.timeout)
		defer tm.Stop()
		w.timeout = tm.C
	}
	switch spec.kind {
	case waitWindow:
		return w.windows()
	case waitSettle, waitChange:
		return w.screen()
	}
	return w.exit()
}

// waiter runs one wait.
type waiter struct {
	a       *app
	t       ctl.Target
	spec    waitSpec
	start   time.Time
	timeout <-chan time.Time
}

func (w *waiter) head(timedOut bool) waitHead {
	return waitHead{Condition: w.spec.kind, WaitedMS: time.Since(w.start).Milliseconds(), TimedOut: timedOut}
}

// timedOut is the start of every timeout message.
func (w *waiter) timedOut() string {
	return fmt.Sprintf("wait timed out after %v waiting for %s", w.spec.timeout, w.spec.describe())
}

// sessionErr turns a failed control call into an error that says the
// session may have ended.
func (w *waiter) sessionErr(err error) error {
	if re, ok := errors.AsType[*proto.RemoteError](err); ok && re.Code == proto.CodeStopping {
		return fmt.Errorf("session %s is stopping", w.t.Name)
	}
	if _, ok := errors.AsType[*proto.RemoteError](err); !ok && w.a.ctx.Err() == nil {
		return fmt.Errorf("session %s: %w (did it end?)", w.t.Name, err)
	}
	return err
}

// windows polls the session's windows op until the window condition
// holds.
func (w *waiter) windows() error {
	tick := time.NewTicker(waitPoll)
	defer tick.Stop()
	var last []proto.Window
	var lastErr error
	for {
		var reply proto.WindowsReply
		err := proto.Call(w.a.ctx, w.t.ControlSocket, proto.Request{Op: proto.OpWindows}, &reply)
		if re, ok := errors.AsType[*proto.RemoteError](err); ok && re.Code != proto.CodeStopping {
			// The session answered but listing failed (wmctrl lost a
			// race with a closing window): try again.
			lastErr = err
		} else if err != nil {
			return w.sessionErr(err)
		} else {
			lastErr = nil
			last = reply.Windows
			m := w.spec.matches(reply.Windows)
			if (len(m) > 0) != w.spec.gone {
				return w.printWindows(m, false)
			}
		}
		select {
		case <-w.a.ctx.Done():
			return w.a.ctx.Err()
		case <-w.timeout:
			if lastErr != nil && last == nil {
				if w.spec.json {
					if err := w.printWindows(nil, true); err != nil {
						return err
					}
				}
				return timeoutError("%s; listing the windows failed: %v", w.timedOut(), lastErr)
			}
			shown := last
			what := "the session's windows now"
			if w.spec.gone {
				shown, what = w.spec.matches(last), "these still match"
			}
			if w.spec.json {
				if err := w.printWindows(shown, true); err != nil {
					return err
				}
			}
			return timeoutError("%s; %s:\n%s", w.timedOut(), what, ctl.FormatWindows(shown, w.spec.raw))
		case <-tick.C:
		}
	}
}

// printWindows prints the window condition's result.
func (w *waiter) printWindows(ws []proto.Window, timedOut bool) error {
	if w.spec.json {
		return writeJSON(w.a.stdout, waitWindowJSON{waitHead: w.head(timedOut), Windows: ctl.WindowsJSON(ws, w.spec.raw)})
	}
	if timedOut || len(ws) == 0 {
		return nil
	}
	_, err := fmt.Fprintln(w.a.stdout, ctl.FormatWindows(ws, w.spec.raw))
	return err
}

// exit polls the session's info op until the run with the pid has
// ended.
func (w *waiter) exit() error {
	tick := time.NewTicker(waitPoll)
	defer tick.Stop()
	id := 0
	for {
		var info proto.InfoReply
		if err := proto.Call(w.a.ctx, w.t.ControlSocket, proto.Request{Op: proto.OpInfo}, &info); err != nil {
			return w.sessionErr(err)
		}
		run, ok := findRun(info.Runs, id, w.spec.pid)
		if !ok {
			if id == 0 {
				return fmt.Errorf("pid %d is not a program that session %q tracks; wait --exit takes the pid that run --detach printed, or a foreground run's", w.spec.pid, w.t.Name)
			}
			return fmt.Errorf("session %s no longer lists pid %d", w.t.Name, w.spec.pid)
		}
		id = run.ID
		if run.EndedAt != nil {
			return w.printExit(run)
		}
		select {
		case <-w.a.ctx.Done():
			return w.a.ctx.Err()
		case <-w.timeout:
			if w.spec.json {
				if err := writeJSON(w.a.stdout, waitExitJSON{waitHead: w.head(true), PID: w.spec.pid}); err != nil {
					return err
				}
			}
			return timeoutError("%s; it is still running", w.timedOut())
		case <-tick.C:
		}
	}
}

// findRun finds the run with id, or when id is 0 the newest run with
// pid that is still running, else the newest with pid.
func findRun(runs []proto.RunInfo, id, pid int) (proto.RunInfo, bool) {
	var ended *proto.RunInfo
	for i := len(runs) - 1; i >= 0; i-- {
		r := runs[i]
		if id != 0 {
			if r.ID == id {
				return r, true
			}
			continue
		}
		if r.PID != pid {
			continue
		}
		if r.EndedAt == nil {
			return r, true
		}
		if ended == nil {
			ended = &runs[i]
		}
	}
	if ended != nil {
		return *ended, true
	}
	return proto.RunInfo{}, false
}

// printExit prints how a run ended.
func (w *waiter) printExit(r proto.RunInfo) error {
	if w.spec.json {
		return writeJSON(w.a.stdout, waitExitJSON{waitHead: w.head(false), PID: r.PID, Exited: true, ExitCode: r.ExitCode, Signal: r.Signal})
	}
	var line string
	switch {
	case r.Signal != "":
		line = fmt.Sprintf("pid %d killed by signal %s", r.PID, r.Signal)
	case r.ExitCode != nil:
		line = fmt.Sprintf("pid %d exited with status %d", r.PID, *r.ExitCode)
	default:
		line = fmt.Sprintf("pid %d exited; its status is unknown, since a foreground run is not the session's child", r.PID)
	}
	_, err := fmt.Fprintln(w.a.stdout, line)
	return err
}

// screenEvent is one update read by the watcher's goroutine.
type screenEvent struct {
	u       rfb.Update
	differs int
	err     error
}

// screen watches the framebuffer for --settle and --change.
func (w *waiter) screen() error {
	sw, err := ctl.WatchScreen(w.a.ctx, w.t)
	if err != nil {
		return err
	}
	defer sw.Close()
	scr := sw.Screen()
	fw, fh := scr.Size()
	if w.spec.hasRegion {
		r := w.spec.region
		if r.Max.X > fw || r.Max.Y > fh {
			return usageErrorf("wait: --region %d,%d,%d,%d is not inside the %dx%d desktop", r.Min.X, r.Min.Y, r.Dx(), r.Dy(), fw, fh)
		}
		scr.SetRegion(r)
	}
	if w.spec.kind == waitChange {
		if w.spec.from != "" {
			img, err := loadBaseline(w.spec.from, fw, fh)
			if err != nil {
				return err
			}
			if err := scr.SetBaseline(img); err != nil {
				return usageErrorf("wait: --from %s: %v", w.spec.from, err)
			}
			if d := scr.Differs(); d >= w.spec.minPixels {
				return w.printChange(d, false, false)
			}
		} else {
			scr.BaselineCurrent()
		}
	}
	events := make(chan screenEvent)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			u, err := sw.Next()
			ev := screenEvent{u: u, err: err}
			if err == nil {
				ev.differs = sw.Screen().Differs()
			}
			select {
			case events <- ev:
			case <-stop:
				return
			}
			if err != nil {
				return
			}
		}
	}()
	if w.spec.kind == waitSettle {
		return w.settle(events)
	}
	return w.change(events)
}

// settle waits until no update changed at least minPixels pixels for
// the settle duration.
func (w *waiter) settle(events <-chan screenEvent) error {
	last := w.start
	quiet := time.NewTimer(w.spec.settle)
	defer quiet.Stop()
	for {
		select {
		case ev := <-events:
			if ev.err != nil {
				return w.screenErr(ev.err)
			}
			if ev.u.Resized || ev.u.Changed >= w.spec.minPixels {
				last = time.Now()
				quiet.Reset(w.spec.settle)
			}
		case <-quiet.C:
			if w.spec.json {
				return writeJSON(w.a.stdout, waitSettleJSON{waitHead: w.head(false), QuietMS: time.Since(last).Milliseconds()})
			}
			return nil
		case <-w.a.ctx.Done():
			return w.a.ctx.Err()
		case <-w.timeout:
			if w.spec.json {
				if err := writeJSON(w.a.stdout, waitSettleJSON{waitHead: w.head(true), QuietMS: time.Since(last).Milliseconds()}); err != nil {
					return err
				}
			}
			return timeoutError("%s; it last changed %v ago", w.timedOut(), time.Since(last).Round(10*time.Millisecond))
		}
	}
}

// change waits until the screen differs from the baseline in at least
// minPixels pixels, or the desktop is resized.
func (w *waiter) change(events <-chan screenEvent) error {
	most := 0
	for {
		select {
		case ev := <-events:
			if ev.err != nil {
				return w.screenErr(ev.err)
			}
			if ev.u.Resized {
				return w.printChange(ev.differs, true, false)
			}
			if ev.differs >= w.spec.minPixels {
				return w.printChange(ev.differs, false, false)
			}
			most = max(most, ev.differs)
		case <-w.a.ctx.Done():
			return w.a.ctx.Err()
		case <-w.timeout:
			if w.spec.json {
				if err := w.printChange(most, false, true); err != nil {
					return err
				}
			}
			if most == 0 {
				return timeoutError("%s; nothing changed", w.timedOut())
			}
			return timeoutError("%s; at most %d pixels changed, fewer than --min-pixels %d", w.timedOut(), most, w.spec.minPixels)
		}
	}
}

// printChange prints the --change result: JSON only, since the exit
// code says it all.
func (w *waiter) printChange(differs int, resized, timedOut bool) error {
	if !w.spec.json {
		return nil
	}
	return writeJSON(w.a.stdout, waitChangeJSON{waitHead: w.head(timedOut), ChangedPixels: differs, Resized: resized})
}

// screenErr is a failed read of the screen: the desktop went away or
// sent something the watcher can't read.
func (w *waiter) screenErr(err error) error {
	if w.a.ctx.Err() != nil {
		return w.a.ctx.Err()
	}
	return fmt.Errorf("watching the screen of session %s: %w (did it end?)", w.t.Name, err)
}

// loadBaseline reads --from FILE, a PNG of the desktop's size.
func loadBaseline(path string, w, h int) (image.Image, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, usageErrorf("wait: --from: %v", err)
	}
	defer f.Close()
	cfg, err := png.DecodeConfig(f)
	if err != nil {
		return nil, usageErrorf("wait: --from %s is not a PNG: %v", path, err)
	}
	if cfg.Width != w || cfg.Height != h {
		return nil, usageErrorf("wait: --from %s is %dx%d but the desktop is %dx%d; take it with shot -o FILE, without --max-width, at the current size", path, cfg.Width, cfg.Height, w, h)
	}
	if _, err := f.Seek(0, 0); err != nil {
		return nil, err
	}
	img, err := png.Decode(f)
	if err != nil {
		return nil, usageErrorf("wait: --from %s: %v", path, err)
	}
	return img, nil
}
