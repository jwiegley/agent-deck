package core

import (
	"testing"

	"github.com/asheshgoplani/agent-deck/internal/session"
)

// group.list keeps queued sessions distinct and counts starting as idle.
func TestGroupStatusCountsStartingAsIdleAndQueuedSeparately(t *testing.T) {
	var sessions []*session.Instance
	for _, st := range []session.Status{
		session.StatusRunning, session.StatusWaiting, session.StatusIdle,
		session.StatusStarting, session.StatusQueued, session.StatusStopped, session.StatusError,
	} {
		sessions = append(sessions, &session.Instance{Status: st})
	}
	got := groupStatus(sessions)
	want := GroupStatus{Running: 1, Waiting: 1, Idle: 2, Stopped: 1, Error: 1, Queued: 1}
	if got != want {
		t.Fatalf("groupStatus = %+v, want %+v", got, want)
	}
	if sum := got.Running + got.Waiting + got.Idle + got.Stopped + got.Error + got.Queued; sum != len(sessions) {
		t.Fatalf("buckets sum to %d for %d sessions", sum, len(sessions))
	}
}
