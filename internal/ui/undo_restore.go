package ui

import "github.com/asheshgoplani/agent-deck/internal/session"

// undoPrevState is what a deleted session looked like before the delete
// killed it: an undo brings it back in that state (TUI-7). The zero value
// (state not captured) restarts on undo, as every undo did before.
type undoPrevState struct {
	captured bool
	status   session.Status
	archived bool
}

// captureUndoState records inst's state for an undo. Call it before the
// delete kills the session: Kill writes StatusStopped.
func captureUndoState(inst *session.Instance) undoPrevState {
	return undoPrevState{
		captured: true,
		status:   inst.GetStatusThreadSafe(),
		archived: inst.IsArchived(),
	}
}

// wantsRestart reports whether an undo should start the session again: only
// one that was active when it was deleted. A stopped, errored or archived
// session comes back without a process.
func (p undoPrevState) wantsRestart() bool {
	if !p.captured {
		return true
	}
	if p.archived {
		return false
	}
	return p.status != session.StatusStopped && p.status != session.StatusError
}
