package proc

import (
	"os/exec"
	"runtime"
	"sync"
)

// StartLocked starts cmd from one OS thread that stays alive for the
// life of the process.
//
// PR_SET_PDEATHSIG (SysProcAttr.Pdeathsig) fires when the thread that
// forked the child exits, not when the process does. The Go runtime ends
// a thread when a goroutine that locked it with runtime.LockOSThread
// returns without unlocking, so a child forked from an ordinary
// goroutine could get its death signal while the session is still
// running, if some code later locks and abandons that thread. Forking
// every such child from a goroutine that locks its thread and never
// returns makes the signal mean "the process died".
func StartLocked(cmd *exec.Cmd) error {
	spawnOnce.Do(func() {
		spawnReqs = make(chan spawnReq)
		go spawnLoop()
	})
	done := make(chan error, 1)
	spawnReqs <- spawnReq{cmd: cmd, done: done}
	return <-done
}

type spawnReq struct {
	cmd  *exec.Cmd
	done chan<- error
}

var (
	spawnOnce sync.Once
	spawnReqs chan spawnReq
)

func spawnLoop() {
	runtime.LockOSThread()
	for r := range spawnReqs {
		r.done <- r.cmd.Start()
	}
}
