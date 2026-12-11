// Package resolve computes a session's owner and finds the session a
// command targets.
//
// Resolution order for every command that targets a session:
//
//  1. --session NAME
//  2. AGENT_DISPLAY_SESSION
//  3. the process tree: the live sessions whose owner, or one of whose
//     co-owners (agents running `attach`), is the caller or an ancestor
//     of the caller
//  4. otherwise a *LookupError (exit 4) listing the running sessions
//
// An unknown name at step 1 or 2 is a *LookupError, never a fall through
// to the next step. Nothing here talks to the dashboard or to a session's
// control socket: everything comes from session.json files and /proc.
package resolve

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/richard-cutler/agent-display/internal/config"
	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/proto"
)

// Rules say which ancestors are skipped when computing an owner.
type Rules struct {
	// Shells are basenames that are skipped when their argv contains
	// "-c" (a command shell). An interactive shell can be an owner.
	//
	// "-c" counts as a shell option anywhere before the first operand,
	// including inside a cluster such as "-lc" or "-ec" (Codex runs
	// commands through `bash -lc`), and fish's "--command". Arguments
	// after the command string or script name are not looked at.
	Shells []string
	// Wrappers are basenames that are always skipped.
	Wrappers []string
}

// RulesFrom takes the rules from the [owner] config table.
func RulesFrom(c config.Owner) Rules {
	return Rules{Shells: c.Shells, Wrappers: c.Wrappers}
}

// Kinds returned by Rules.Classify.
const (
	KindShell   = "command shell"
	KindWrapper = "wrapper"
)

// Classify says why p would be skipped by the owner walk: KindShell,
// KindWrapper, or "" when p can be an owner.
//
// A name matches when either the basename of p's executable or the
// basename of argv[0] is in the list. Both are checked because they
// differ in common cases: /bin/sh is a link to dash on Debian, busybox
// applets have exe busybox and argv[0] sh, and a login shell's argv[0]
// is "-bash" (the leading "-" is ignored).
func (r Rules) Classify(p proc.Process) string {
	names := processNames(p)
	if matchAny(names, r.Wrappers) {
		return KindWrapper
	}
	if matchAny(names, r.Shells) && hasDashC(p.Argv) {
		return KindShell
	}
	return ""
}

func processNames(p proc.Process) []string {
	var names []string
	if p.Exe != "" {
		names = append(names, filepath.Base(p.Exe))
	}
	if len(p.Argv) > 0 && p.Argv[0] != "" {
		names = append(names, strings.TrimPrefix(filepath.Base(p.Argv[0]), "-"))
	}
	if len(names) == 0 && p.Comm != "" {
		names = append(names, p.Comm)
	}
	return names
}

func matchAny(names, list []string) bool {
	for _, n := range names {
		if slices.Contains(list, n) {
			return true
		}
	}
	return false
}

// hasDashC reports whether a shell's argv has the -c option before its
// first operand. "-o NAME" and "-O NAME" (bash, zsh) take an argument,
// so that argument is skipped rather than taken as the first operand.
func hasDashC(argv []string) bool {
	for i := 1; i < len(argv); i++ {
		a := argv[i]
		switch {
		case a == "--" || a == "-" || a == "":
			return false
		case a == "--command" || strings.HasPrefix(a, "--command="):
			return true
		case strings.HasPrefix(a, "--"):
			continue
		case a[0] == '-' || a[0] == '+':
			if a[0] == '-' && strings.ContainsRune(a[1:], 'c') {
				return true
			}
			if strings.ContainsAny(a[1:], "oO") {
				i++
			}
		default:
			return false
		}
	}
	return false
}

// Owner returns the owner for a session process with pid self: the
// nearest ancestor of self (self excluded) that is neither a command
// shell nor a wrapper under rules. It returns an error if the walk
// reaches pid 1 (or a process it can't read) without finding one, or if
// the only candidate is pid 1.
func Owner(r proc.Reader, self int, rules Rules) (proc.Process, error) {
	chain, err := proc.Chain(r, self)
	if err != nil {
		return proc.Process{}, fmt.Errorf("owner: %w", err)
	}
	for _, p := range chain[1:] {
		if p.PID == 1 {
			return proc.Process{}, errors.New("owner: every ancestor up to pid 1 is a command shell or wrapper; pass --owner-pid")
		}
		if rules.Classify(p) == "" {
			return p, nil
		}
	}
	last := chain[len(chain)-1]
	return proc.Process{}, fmt.Errorf("owner: can't read the parent (pid %d) of pid %d, and no ancestor before it can be an owner; pass --owner-pid", last.PPID, last.PID)
}

// OwnerByPID is Owner for `session --owner-pid PID`: it reads pid and
// returns it as the owner, or an error wrapping proc.ErrGone.
func OwnerByPID(r proc.Reader, pid int) (proc.Process, error) {
	p, err := r.Read(pid)
	if err != nil {
		return proc.Process{}, fmt.Errorf("owner pid %d: %w", pid, err)
	}
	return p, nil
}

// Live returns the live sessions, sorted by name: every
// <p.SessionsDir()>/*/session.json that parses (proto.ParseSessionInfo,
// read with paths.ReadFileNoFollow and proto.MaxSessionJSON) and whose
// PID is running with Start. Unreadable or stale entries are skipped,
// not removed: the session process removes its own directory, and a
// stale one is cleaned up by the next session that allocates the name.
// A missing sessions directory is an empty list, not an error.
//
// An entry whose session.json names a different session than its
// directory is skipped too, and so is one from another boot or pid
// namespace (proto.SessionInfo.Foreign).
func Live(r proc.Reader, p paths.Paths) ([]proto.SessionInfo, error) {
	ents, err := os.ReadDir(p.SessionsDir())
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("sessions: %w", err)
	}
	var out []proto.SessionInfo
	for _, e := range ents {
		name := e.Name()
		if !e.IsDir() || !proto.ValidName(name) {
			continue
		}
		b, err := paths.ReadFileNoFollow(p.SessionJSON(name), proto.MaxSessionJSON)
		if err != nil {
			continue
		}
		s, err := proto.ParseSessionInfo(b)
		if err != nil || s.Name != name {
			continue
		}
		// From another boot (stale) or another pid namespace (its pids
		// mean other processes here): not a session of this system.
		if s.Foreign() != "" {
			continue
		}
		if !proc.Alive(r, s.ID()) {
			continue
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Matches returns the sessions in sessions whose owner or one of whose
// co-owners (pid and start time) is caller or one of caller's
// ancestors, in the order given.
func Matches(r proc.Reader, caller int, sessions []proto.SessionInfo) []proto.SessionInfo {
	chain, err := proc.Chain(r, caller)
	if err != nil {
		return nil
	}
	return matchChain(chain, sessions)
}

func matchChain(chain []proc.Process, sessions []proto.SessionInfo) []proto.SessionInfo {
	ids := chainIDs(chain)
	var out []proto.SessionInfo
	for _, s := range sessions {
		if ok, _ := matchSession(ids, s); ok {
			out = append(out, s)
		}
	}
	return out
}

func chainIDs(chain []proc.Process) map[proc.Identity]bool {
	ids := make(map[proc.Identity]bool, len(chain))
	for _, p := range chain {
		ids[p.Identity] = true
	}
	return ids
}

// matchSession reports whether s belongs to the process tree ids. When
// it does only through a co-owner, that co-owner is returned too; a
// match through the owner returns nil.
func matchSession(ids map[proc.Identity]bool, s proto.SessionInfo) (bool, *proto.CoOwner) {
	if s.Owner.PID > 0 && ids[s.Owner.ID()] {
		return true, nil
	}
	for _, c := range s.CoOwners {
		if c.PID > 0 && ids[c.ID()] {
			return true, &c
		}
	}
	return false, nil
}

// coOwnerMatches maps the name of each session in sessions that matches
// chain only through a co-owner to that co-owner.
func coOwnerMatches(chain []proc.Process, sessions []proto.SessionInfo) map[string]proto.CoOwner {
	ids := chainIDs(chain)
	var out map[string]proto.CoOwner
	for _, s := range sessions {
		if _, c := matchSession(ids, s); c != nil {
			if out == nil {
				out = map[string]proto.CoOwner{}
			}
			out[s.Name] = *c
		}
	}
	return out
}

// How a session was found (Found.Via).
const (
	ViaFlag = "--session"
	ViaEnv  = "AGENT_DISPLAY_SESSION"
	ViaTree = "process tree"
)

// Query is one lookup.
type Query struct {
	// Name is --session; "" when not given.
	Name string
	// EnvName is $AGENT_DISPLAY_SESSION; "" when unset.
	EnvName string
	// Caller is the pid whose ancestors are matched, normally os.Getpid().
	Caller int
}

// Found is a successful lookup.
type Found struct {
	Session proto.SessionInfo
	Via     string
	// CoOwner is set when Via is ViaTree and the session matched through
	// this co-owner rather than its owner.
	CoOwner *proto.CoOwner
}

// LookupError is a lookup that found no session or several. Its Error
// text is the whole message the CLI prints, including the list of
// running sessions (name, display, owner exe and pid, cwd), or "no
// sessions are running". The CLI exits ExitNoSession for it.
type LookupError struct {
	// Reason is the first line, e.g. `no session named "x"`,
	// `no session belongs to this process tree`, or
	// `2 sessions belong to this process tree; pick one with --session`.
	Reason string
	// Running are the live sessions at the time of the lookup.
	Running []proto.SessionInfo
	// Yours names the sessions of Running that belong to the caller's
	// process tree, marked in the list; set when several do.
	Yours map[string]bool
	// Named is set when a name was looked up and no live session has it:
	// the message then says a session started a moment ago may not be
	// registered yet.
	Named bool
}

// NotYetHint is the line a *LookupError with Named adds.
const NotYetHint = "a session that was just started may not have registered yet: wait for its ready line, then try again"

func (e *LookupError) Error() string {
	var b strings.Builder
	b.WriteString(e.Reason)
	b.WriteString("\n")
	if e.Named {
		b.WriteString(NotYetHint + "\n")
	}
	if len(e.Running) == 0 {
		b.WriteString("no sessions are running")
		return b.String()
	}
	b.WriteString("running sessions:\n")
	tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	for _, s := range e.Running {
		exe := s.Owner.Exe
		if exe == "" {
			exe = "?"
		}
		mark := ""
		if e.Yours[s.Name] {
			mark = "\t(yours)"
		}
		fmt.Fprintf(tw, "  %s\t%s\towner %s (pid %d)\t%s%s\n", s.Name, s.Display, exe, s.Owner.PID, s.Cwd, mark)
	}
	tw.Flush()
	return strings.TrimRight(b.String(), "\n")
}

// ExitCode makes LookupError map to exit 4.
func (e *LookupError) ExitCode() int { return proto.ExitNoSession }

// Find resolves q in the order above. A name that isn't a valid session
// name, or names no live session, is a *LookupError.
func Find(r proc.Reader, p paths.Paths, q Query) (Found, error) {
	live, err := Live(r, p)
	if err != nil {
		return Found{}, err
	}
	var chain []proc.Process
	if q.Name == "" && q.EnvName == "" {
		chain, err = proc.Chain(r, q.Caller)
		if err != nil {
			return Found{}, fmt.Errorf("process tree: %w", err)
		}
	}
	return find(q, live, chain)
}

// find is Find over one snapshot of the live sessions and the caller's
// chain, so Explain reports the same data the lookup used.
func find(q Query, live []proto.SessionInfo, chain []proc.Process) (Found, error) {
	byName := func(name, via, from string) (Found, error) {
		if !proto.ValidName(name) {
			return Found{}, &LookupError{Reason: fmt.Sprintf("%q%s is not a valid session name", name, from), Running: live}
		}
		for _, s := range live {
			if s.Name == name {
				return Found{Session: s, Via: via}, nil
			}
		}
		return Found{}, &LookupError{Reason: fmt.Sprintf("no session named %q%s", name, from), Running: live, Named: true}
	}
	switch {
	case q.Name != "":
		return byName(q.Name, ViaFlag, "")
	case q.EnvName != "":
		return byName(q.EnvName, ViaEnv, " (from AGENT_DISPLAY_SESSION)")
	}
	m := matchChain(chain, live)
	switch len(m) {
	case 1:
		_, co := matchSession(chainIDs(chain), m[0])
		return Found{Session: m[0], Via: ViaTree, CoOwner: co}, nil
	case 0:
		return Found{}, &LookupError{Reason: "no session belongs to this process tree", Running: live}
	}
	yours := make(map[string]bool, len(m))
	for _, s := range m {
		yours[s.Name] = true
	}
	return Found{}, &LookupError{Reason: fmt.Sprintf("%d sessions belong to this process tree (marked yours below); pick one with --session", len(m)), Running: live, Yours: yours}
}

// Report is what `whoami` prints.
type Report struct {
	// Chain is the caller and its ancestors, nearest first.
	Chain []proc.Process
	// Owner is the owner a session started from the caller would get
	// (Owner(r, q.Caller, rules)); nil with OwnerErr set if none.
	Owner    *proc.Process
	OwnerErr string
	// Live are the running sessions; Matches the ones matching the caller.
	Live    []proto.SessionInfo
	Matches []proto.SessionInfo
	// CoOwned maps the name of each of Matches that matched only through
	// a co-owner to that co-owner.
	CoOwned map[string]proto.CoOwner
	// Found is the lookup's result, nil with FindErr set if it failed.
	Found   *Found
	FindErr error
}

// Explain runs the lookup for q and records every step, for `whoami`.
// Matches is filled from the process tree even when a name decides the
// lookup, so a mismatch between the two shows.
func Explain(r proc.Reader, p paths.Paths, q Query, rules Rules) Report {
	var rep Report
	chain, chainErr := proc.Chain(r, q.Caller)
	rep.Chain = chain
	if o, err := Owner(r, q.Caller, rules); err != nil {
		rep.OwnerErr = err.Error()
	} else {
		rep.Owner = &o
	}
	live, err := Live(r, p)
	if err != nil {
		rep.FindErr = err
		return rep
	}
	rep.Live = live
	rep.Matches = matchChain(chain, live)
	rep.CoOwned = coOwnerMatches(chain, live)
	if chainErr != nil && q.Name == "" && q.EnvName == "" {
		rep.FindErr = fmt.Errorf("process tree: %w", chainErr)
		return rep
	}
	f, err := find(q, live, chain)
	if err != nil {
		rep.FindErr = err
	} else {
		rep.Found = &f
	}
	return rep
}
