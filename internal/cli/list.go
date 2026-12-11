package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/richard-cutler/agent-display/internal/fence"
	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/proto"
)

// listInfoTimeout bounds each session's info call in `list`.
const listInfoTimeout = time.Second

// listEntry is one session in `list --json`: session.json plus what the
// session's info op reports. Viewers and HumanActive are null when the
// session didn't answer.
type listEntry struct {
	proto.SessionInfo
	// CoOwners is SessionInfo.CoOwners, always an array here.
	CoOwners      []proto.CoOwner `json:"co_owners"`
	Viewers       *int            `json:"viewers"`
	HumanActive   *bool           `json:"human_active"`
	UptimeSeconds int64           `json:"uptime_seconds"`
}

// cmdList is `list [--json]`: the live sessions (resolve.Live) with
// name, display, size, owner and co-owners, cwd, uptime and viewers. Viewers come from
// each session's info op (short timeout; shown as "-" when it doesn't
// answer).
func cmdList(a *app, args []string) error {
	f := a.flags("list", "[--json]")
	var asJSON bool
	f.BoolVar(&asJSON, "json", false, "print JSON")
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if err := f.nargs(pos, 0, 0); err != nil {
		return err
	}
	p, err := a.paths()
	if err != nil {
		return err
	}
	live, err := liveSessions(p)
	if err != nil {
		return err
	}
	entries := listEntries(a.ctx, p, live, time.Now())
	if asJSON {
		return json.NewEncoder(a.stdout).Encode(entries)
	}
	return writeList(a.stdout, entries)
}

// listEntries asks every session for its info at once.
func listEntries(ctx context.Context, p paths.Paths, live []proto.SessionInfo, now time.Time) []listEntry {
	out := make([]listEntry, len(live))
	var wg sync.WaitGroup
	for i, s := range live {
		out[i] = listEntry{SessionInfo: s, CoOwners: s.CoOwners, UptimeSeconds: int64(now.Sub(s.StartedAt).Seconds())}
		if out[i].CoOwners == nil {
			out[i].CoOwners = []proto.CoOwner{}
		}
		wg.Go(func() {
			cctx, cancel := context.WithTimeout(ctx, listInfoTimeout)
			defer cancel()
			var r proto.InfoReply
			if proto.Call(cctx, p.ControlSock(s.Name), proto.Request{Op: proto.OpInfo}, &r) == nil {
				out[i].Viewers, out[i].HumanActive = &r.Viewers, &r.HumanActive
				out[i].Ask = r.Ask
				if r.State != "" {
					out[i].State = r.State
				}
				if r.Width > 0 {
					out[i].Width, out[i].Height = r.Width, r.Height
				}
			}
		})
	}
	wg.Wait()
	return out
}

// writeList prints the table. The STATE of a session with an open ask
// ends in ", asking". Owner and cwd come from other programs, so
// control and bidi formatting characters are taken out (--json keeps
// them as they are).
func writeList(w io.Writer, entries []listEntry) error {
	if len(entries) == 0 {
		_, err := fmt.Fprintln(w, "no sessions are running")
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tDISPLAY\tSIZE\tSTATE\tOWNER\tUPTIME\tVIEWERS\tCWD")
	for _, e := range entries {
		viewers := "-"
		if e.Viewers != nil {
			viewers = strconv.Itoa(*e.Viewers)
		}
		display, state := e.Display, e.State
		if display == "" {
			display = "-"
		}
		if state == "" {
			state = "-"
		}
		if e.Ask != nil {
			state += ", asking"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", e.Name, display, e.Size(), state,
			fence.OneLine(ownersLabel(e.SessionInfo, e.CoOwners)), uptime(time.Duration(e.UptimeSeconds)*time.Second), viewers, fence.OneLine(e.Cwd))
	}
	return tw.Flush()
}

// listMaxCoOwners is how many co-owners the table names; the rest are
// counted.
const listMaxCoOwners = 2

// ownersLabel is the OWNER column: "claude 1234", "(exited)" after it
// when the owner has exited, then the co-owners: "claude 1234, codex
// 5678" or "claude 1234, codex 5678, aider 9012, +2".
func ownersLabel(s proto.SessionInfo, co []proto.CoOwner) string {
	var label strings.Builder
	label.WriteString(ownerLabel(s.Owner))
	if s.OwnerExited {
		label.WriteString(" (exited)")
	}
	for i, c := range co {
		if i == listMaxCoOwners {
			label.WriteString(fmt.Sprintf(", +%d", len(co)-i))
			break
		}
		label.WriteString(", " + ownerLabel(c.Owner))
	}
	return label.String()
}

// ownerLabel is "claude 1234": the basename of the owner's argv[0] (an
// executable can be a versioned file such as .../versions/2.1.0), else
// of its executable, and its pid.
func ownerLabel(o proto.Owner) string {
	name := "?"
	switch {
	case len(o.Cmdline) > 0 && o.Cmdline[0] != "":
		name = filepath.Base(o.Cmdline[0])
	case o.Exe != "":
		name = filepath.Base(o.Exe)
	}
	return name + " " + strconv.Itoa(o.PID)
}

// uptime formats d as 45s, 12m, 3h05m or 2d04h.
func uptime(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d/time.Second))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d/time.Minute))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh%02dm", int(d/time.Hour), int(d%time.Hour/time.Minute))
	}
	return fmt.Sprintf("%dd%02dh", int(d/(24*time.Hour)), int(d%(24*time.Hour)/time.Hour))
}
