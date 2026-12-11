package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"unicode"

	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/resolve"
	"github.com/richard-cutler/agent-display/internal/sessenv"
)

// whoamiReader and whoamiCaller are the process table and the caller pid
// whoami reports on; tests replace them.
var (
	whoamiReader proc.Reader = proc.Host
	whoamiCaller             = os.Getpid
)

// cmdWhoami is `whoami [--json] [-s NAME]`: print resolve.Explain's
// report: the process chain (pid, start, name, argv), the owner a
// session started here would get, the live sessions, the matches and
// the lookup's result.
//
// It exits 0 whenever it could print the report, also when the lookup
// fails: the failure is part of the report.
func cmdWhoami(a *app, args []string) error {
	f := a.flags("whoami", "[--json] [-s NAME]")
	var name string
	var asJSON bool
	f.session(&name)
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
	c, err := a.config()
	if err != nil {
		return err
	}
	rules := resolve.RulesFrom(c.Owner)
	q := resolve.Query{Name: name, EnvName: a.getenv(sessenv.EnvSession), Caller: whoamiCaller()}
	rep := resolve.Explain(whoamiReader, p, q, rules)
	if asJSON {
		enc := json.NewEncoder(a.stdout)
		enc.SetIndent("", "  ")
		enc.SetEscapeHTML(false)
		return enc.Encode(whoamiJSONFrom(rep, q, rules))
	}
	writeWhoami(a.stdout, rep, q, rules)
	return nil
}

type whoamiProc struct {
	PID   int      `json:"pid"`
	Start uint64   `json:"start"`
	PPID  int      `json:"ppid"`
	Name  string   `json:"name"`
	Exe   string   `json:"exe"`
	Comm  string   `json:"comm"`
	Argv  []string `json:"argv"`
	// Skip is "command shell" or "wrapper" when the owner walk skips
	// this process, else "".
	Skip string `json:"skip"`
}

type whoamiJSON struct {
	Caller   int                 `json:"caller"`
	Session  string              `json:"session_flag"`
	Env      string              `json:"session_env"`
	Chain    []whoamiProc        `json:"chain"`
	Owner    *whoamiProc         `json:"owner"`
	OwnerErr string              `json:"owner_error,omitempty"`
	Live     []proto.SessionInfo `json:"live"`
	Matches  []proto.SessionInfo `json:"matches"`
	// CoOwned maps each match that matched only through a co-owner to
	// that co-owner.
	CoOwned map[string]proto.CoOwner `json:"co_owned,omitempty"`
	Found   *string                  `json:"found"`
	Via     string                   `json:"via,omitempty"`
	// FoundCoOwner is the co-owner the found session matched through.
	FoundCoOwner *proto.CoOwner `json:"found_co_owner,omitempty"`
	FindErr      string         `json:"find_error,omitempty"`
}

func whoamiProcFrom(p proc.Process, rules resolve.Rules) whoamiProc {
	argv := p.Argv
	if argv == nil {
		argv = []string{}
	}
	return whoamiProc{PID: p.PID, Start: p.Start, PPID: p.PPID, Name: p.Name(), Exe: p.Exe, Comm: p.Comm, Argv: argv, Skip: rules.Classify(p)}
}

func whoamiJSONFrom(rep resolve.Report, q resolve.Query, rules resolve.Rules) whoamiJSON {
	out := whoamiJSON{
		Caller: q.Caller, Session: q.Name, Env: q.EnvName,
		Chain: []whoamiProc{}, OwnerErr: rep.OwnerErr,
		Live: rep.Live, Matches: rep.Matches, CoOwned: rep.CoOwned,
	}
	if out.Live == nil {
		out.Live = []proto.SessionInfo{}
	}
	if out.Matches == nil {
		out.Matches = []proto.SessionInfo{}
	}
	for _, p := range rep.Chain {
		out.Chain = append(out.Chain, whoamiProcFrom(p, rules))
	}
	if rep.Owner != nil {
		o := whoamiProcFrom(*rep.Owner, rules)
		out.Owner = &o
	}
	if rep.Found != nil {
		n := rep.Found.Session.Name
		out.Found = &n
		out.Via = rep.Found.Via
		out.FoundCoOwner = rep.Found.CoOwner
	}
	if rep.FindErr != nil {
		out.FindErr = rep.FindErr.Error()
	}
	return out
}

// whoamiMaxArgv bounds one process's argv in the text output; agents'
// command shells carry whole scripts in their argv. --json prints it in
// full.
const whoamiMaxArgv = 160

func writeWhoami(w io.Writer, rep resolve.Report, q resolve.Query, rules resolve.Rules) {
	ownerPID := 0
	if rep.Owner != nil {
		ownerPID = rep.Owner.PID
	}
	fmt.Fprintf(w, "process chain (caller first):\n")
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "  PID\tSTART\tNAME\tROLE\tARGV\n")
	for i, p := range rep.Chain {
		role := rules.Classify(p)
		switch {
		case i == 0:
			role = "caller"
		case p.PID == ownerPID:
			role = "owner"
		case role != "":
			role += ", skipped"
		}
		fmt.Fprintf(tw, "  %d\t%d\t%s\t%s\t%s\n", p.PID, p.Start, whoamiText(p.Name()), role, whoamiArgv(p.Argv))
	}
	tw.Flush()
	if len(rep.Chain) == 0 {
		fmt.Fprintf(w, "  (pid %d can't be read)\n", q.Caller)
	}

	fmt.Fprintln(w)
	if rep.Owner != nil {
		o := rep.Owner
		fmt.Fprintf(w, "owner a session started here would get: pid %d start %d exe %s\n", o.PID, o.Start, whoamiText(o.Exe))
	} else {
		fmt.Fprintf(w, "owner a session started here would get: none (%s)\n", rep.OwnerErr)
	}

	fmt.Fprintln(w)
	if len(rep.Live) == 0 {
		fmt.Fprintf(w, "live sessions: none\n")
	} else {
		fmt.Fprintf(w, "live sessions:\n")
		match := map[string]bool{}
		for _, s := range rep.Matches {
			match[s.Name] = true
		}
		tw = tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintf(tw, "  NAME\tDISPLAY\tOWNER PID\tOWNER START\tOWNER EXE\tMATCHES\n")
		for _, s := range rep.Live {
			m := "no"
			if c, ok := rep.CoOwned[s.Name]; ok {
				m = fmt.Sprintf("yes, through co-owner pid %d", c.PID)
			} else if match[s.Name] {
				m = "yes"
			}
			fmt.Fprintf(tw, "  %s\t%s\t%d\t%d\t%s\t%s\n", s.Name, s.Display, s.Owner.PID, s.Owner.Start, whoamiText(s.Owner.Exe), m)
		}
		tw.Flush()
	}

	fmt.Fprintln(w)
	switch {
	case q.Name != "":
		fmt.Fprintf(w, "--session: %s\n", whoamiText(q.Name))
	case q.EnvName != "":
		fmt.Fprintf(w, "AGENT_DISPLAY_SESSION: %s\n", whoamiText(q.EnvName))
	}
	if rep.Found != nil && rep.Found.CoOwner != nil {
		c := rep.Found.CoOwner
		fmt.Fprintf(w, "lookup: session %s (via %s, through co-owner pid %d exe %s)\n", rep.Found.Session.Name, rep.Found.Via, c.PID, whoamiText(c.Exe))
	} else if rep.Found != nil {
		fmt.Fprintf(w, "lookup: session %s (via %s)\n", rep.Found.Session.Name, rep.Found.Via)
	} else if rep.FindErr != nil {
		msg := strings.ReplaceAll(rep.FindErr.Error(), "\n", "\n  ")
		fmt.Fprintf(w, "lookup failed: %s\n", msg)
	}
}

// whoamiArgv renders argv on one line, quoting arguments with spaces or
// control characters, cut to whoamiMaxArgv.
func whoamiArgv(argv []string) string {
	if len(argv) == 0 {
		return "-"
	}
	parts := make([]string, len(argv))
	for i, a := range argv {
		parts[i] = whoamiText(a)
	}
	s := strings.Join(parts, " ")
	if r := []rune(s); len(r) > whoamiMaxArgv {
		s = string(r[:whoamiMaxArgv]) + "..."
	}
	return s
}

// whoamiText quotes s when it is empty or holds spaces or unprintable
// characters, so program-written text can't break the terminal layout.
func whoamiText(s string) string {
	if s == "" {
		return `""`
	}
	for _, r := range s {
		if unicode.IsSpace(r) || !unicode.IsPrint(r) || r == '"' {
			return strconv.Quote(s)
		}
	}
	return s
}
