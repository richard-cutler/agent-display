package session

import (
	"context"
	"time"

	"github.com/richard-cutler/agent-display/internal/ctl"
	"github.com/richard-cutler/agent-display/internal/dashboard"
	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/resolve"
)

// The session reaches the process table, the desktop control tools and
// the dashboard through the interfaces below, so its tests can replace
// them. The defaults call packages proc, resolve, ctl and dashboard.

// sysOps is what the session needs from /proc and the kernel.
type sysOps interface {
	proc.Reader
	Self() (proc.Identity, error)
	// Children returns pid's direct children.
	Children(pid int) ([]int, error)
	// Descendants returns every descendant of pid, parents first.
	Descendants(pid int) ([]int, error)
	OpenPidfd(id proc.Identity) (pidWaiter, error)
	SetChildSubreaper() error
	Owner(self int, rules resolve.Rules) (proc.Process, error)
	OwnerByPID(pid int) (proc.Process, error)
}

// pidWaiter is an open pidfd.
type pidWaiter interface {
	Wait(ctx context.Context) error
	Close() error
}

type hostSys struct{}

func (hostSys) Read(pid int) (proc.Process, error) { return proc.Host.Read(pid) }
func (hostSys) Self() (proc.Identity, error)       { return proc.Self() }
func (hostSys) Children(pid int) ([]int, error)    { return proc.Host.Children(pid) }
func (hostSys) Descendants(pid int) ([]int, error) { return proc.Host.Descendants(pid) }
func (hostSys) SetChildSubreaper() error           { return proc.SetChildSubreaper() }
func (hostSys) OwnerByPID(pid int) (proc.Process, error) {
	return resolve.OwnerByPID(proc.Host, pid)
}
func (hostSys) Owner(self int, rules resolve.Rules) (proc.Process, error) {
	return resolve.Owner(proc.Host, self, rules)
}
func (hostSys) OpenPidfd(id proc.Identity) (pidWaiter, error) {
	p, err := proc.OpenPidfd(id)
	if err != nil {
		return nil, err
	}
	return p, nil
}

// defaultSys is used by Run; tests replace it.
var defaultSys sysOps = hostSys{}

// controlOps are the desktop operations behind the windows, focus and
// clip_set ops.
type controlOps interface {
	Windows(ctx context.Context, t ctl.Target) ([]proto.Window, error)
	Focus(ctx context.Context, t ctl.Target, id string) error
	ClipboardServe(ctx context.Context, t ctl.Target, text string) error
}

type hostCtl struct{}

func (hostCtl) Windows(ctx context.Context, t ctl.Target) ([]proto.Window, error) {
	return ctl.Windows(ctx, t)
}
func (hostCtl) Focus(ctx context.Context, t ctl.Target, id string) error {
	return ctl.Focus(ctx, t, id)
}
func (hostCtl) ClipboardServe(ctx context.Context, t ctl.Target, text string) error {
	return ctl.ClipboardServe(ctx, t, text)
}

var defaultCtl controlOps = hostCtl{}

// registrar is the held dashboard registration (*dashboard.Registration).
type registrar interface {
	URL() string
	Update(info proto.SessionInfo)
	Run(run proto.RunInfo)
	Action(a proto.Action)
	Stopping()
	Close() error
	// Dashboard is the dashboard process at the other end of the
	// registration connection; ok is false while unregistered.
	Dashboard() (id proto.Identity, ok bool)
}

// register connects to the dashboard; tests replace it.
var register = func(ctx context.Context, info proto.SessionInfo, runs []proto.RunInfo, o dashboard.ClientOptions) (registrar, error) {
	r, err := dashboard.Register(ctx, info, runs, o)
	if r == nil {
		return nopRegistrar{}, err
	}
	return r, err
}

type nopRegistrar struct{}

func (nopRegistrar) URL() string              { return "" }
func (nopRegistrar) Update(proto.SessionInfo) {}
func (nopRegistrar) Run(proto.RunInfo)        {}
func (nopRegistrar) Stopping()                {}
func (nopRegistrar) Action(proto.Action)      {}
func (nopRegistrar) Close() error             { return nil }
func (nopRegistrar) Dashboard() (proto.Identity, bool) {
	return proto.Identity{}, false
}

// spawnedDashboards lists the dashboards this process spawned; they
// must outlive the session.
var spawnedDashboards = dashboard.SpawnedPIDs

// beforeReady runs between binding control.sock and writing the ready
// state; tests replace it to widen that window.
var beforeReady = func() {}

// now is the clock; tests replace it.
var now = time.Now
