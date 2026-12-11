// This file is the sysOps implementation the tests give the session on
// macOS. There is no /proc to read independently of package proc, so it
// goes through proc.Host.

package session

import (
	"errors"
	"slices"

	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/resolve"
)

type procSys struct{}

func (procSys) Read(pid int) (proc.Process, error) { return proc.Host.Read(pid) }
func (procSys) Self() (proc.Identity, error)       { return proc.Self() }
func (procSys) Children(pid int) ([]int, error)    { return proc.Host.Children(pid) }
func (procSys) Descendants(pid int) ([]int, error) { return proc.Host.Descendants(pid) }
func (procSys) SetChildSubreaper() error           { return nil }

func (procSys) OpenPidfd(id proc.Identity) (pidWaiter, error) {
	p, err := proc.OpenPidfd(id)
	if err != nil {
		return nil, err
	}
	return p, nil
}

func (s procSys) OwnerByPID(pid int) (proc.Process, error) { return s.Read(pid) }

func (s procSys) Owner(self int, rules resolve.Rules) (proc.Process, error) {
	p, err := s.Read(self)
	for err == nil && p.PPID > 1 {
		if p, err = s.Read(p.PPID); err != nil {
			break
		}
		name := p.Name()
		if slices.Contains(rules.Wrappers, name) || (slices.Contains(rules.Shells, name) && slices.Contains(p.Argv, "-c")) {
			continue
		}
		return p, nil
	}
	return proc.Process{}, errors.New("no owner below init")
}
