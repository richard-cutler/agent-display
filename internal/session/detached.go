// This file starts the programs the session owns: detached runs and the
// managed browser.

package session

import (
	"os/exec"
	"syscall"
	"time"

	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/sessenv"
)

// sessionInfo returns the current session.json contents.
func (s *server) sessionInfo() proto.SessionInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.info
}

// runEnv is the environment of a program the session starts for a
// caller whose environment is base: Display.Env, the session's run token
// and, while the managed browser runs, its CDP endpoint.
func (s *server) runEnv(base []string) []string {
	over := []string{sessenv.EnvRun + "=" + s.addToken(s.self)}
	if u := s.browserURL(); u != "" {
		over = append(over, sessenv.EnvCDPURL+"="+u)
	}
	return sessenv.Merge(s.disp.Env(base), over)
}

// startDetached starts cmd as a program the session owns, in its own
// session and process group, with stdout and stderr appended to a new
// <n>.log (openRunLog). It records a proto.RunInfo showing shown and cwd,
// tells the dashboard, and returns the run. Once shutdown has begun it
// refuses with proto.CodeStopping.
//
// start starts cmd; nil means proc.StartLocked, which every start must
// end in. The program gets PR_SET_PDEATHSIG=SIGTERM, so it ends when the
// session is killed without a teardown, and proc.StartLocked forks it
// from a thread that lives as long as the session, since the kernel
// sends that signal when the forking thread exits. macOS has no such
// signal: there a program of a session killed without a teardown keeps
// running until the next session with the same name starts and ends it
// (endSurvivors).
//
// remote, if set, signals the program where it runs when cmd is only
// its local client (launch.Cmd.Signal of the Docker backend); teardown
// signals through it (signalAll).
//
// onExit, if set, runs once the program has exited, before the run is
// marked ended, so teardown waits for it.
func (s *server) startDetached(shown []string, cwd string, cmd *exec.Cmd, remote func(syscall.Signal) error, start func(*exec.Cmd) error, onExit func()) (*runEntry, error) {
	if start == nil {
		start = proc.StartLocked
	}
	s.startMu.RLock()
	defer s.startMu.RUnlock()
	if s.isStopping() {
		return nil, errStopping
	}
	logPath, log, err := s.openRunLog()
	if err != nil {
		return nil, err
	}
	out, drained, err := logPipe(log)
	if err != nil {
		log.Close()
		return nil, err
	}
	cmd.Stdout, cmd.Stderr = out, out
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setsid = true
	proc.SetParentDeathSignal(cmd.SysProcAttr, syscall.SIGTERM)
	err = start(cmd)
	// The program has its copy of the pipe; the copier ends (and closes
	// the log) when the last copy closes.
	out.Close()
	if err != nil {
		return nil, err
	}
	pid := cmd.Process.Pid
	id := proc.Identity{PID: pid}
	if p, err := s.sys.Read(pid); err == nil {
		id.Start = p.Start
	}
	s.mu.Lock()
	s.nextRun++
	n := s.nextRun
	info := proto.RunInfo{ID: n, Argv: proto.CapArgv(append([]string(nil), shown...), proto.MaxStoredArgv), Cwd: cwd, PID: pid, Detached: true, Log: logPath, StartedAt: now()}
	e := s.addRunLocked(info, id, cmd)
	e.remote = remote
	s.mu.Unlock()
	s.log.Info("program started", "run", n, "pid", pid, "argv0", shown[0], "log", logPath)
	// The pids file names the program and its token before the caller
	// hears of it, so a session killed now still has it ended by the
	// next session start.
	s.savePIDs()
	// The start goes to the dashboard before the end can.
	s.registration().Run(info)
	go s.track()
	go func() {
		cmd.Wait()
		select {
		case <-drained:
		case <-time.After(logDrainWait):
		}
		if onExit != nil {
			onExit()
		}
		s.endRun(e, cmd.ProcessState)
	}()
	return e, nil
}
