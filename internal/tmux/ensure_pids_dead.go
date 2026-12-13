// Package tmux provides synchronous, identity-bound process reaping for
// short-lived CLI callers that cannot leave cleanup to a background goroutine.
package tmux

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/asheshgoplani/agent-deck/internal/logging"
)

// EnsurePIDsDead captures process identities and synchronously reaps them.
// Lifecycle callers that mutate tmux first must capture identities before the
// mutation and pass them to EnsureProcessIdentitiesDead instead.
func EnsurePIDsDead(pids []int, timeout time.Duration) error {
	identities, err := CaptureProcessIdentities(pids)
	if err != nil {
		return err
	}
	// Capture first so PID reuse between the allowlist probe and escalation
	// cannot retarget the signal. Never signal an unverified process.
	alive, unverified := filterAliveOurProcesses(pids, time.Now().Add(procProbeBudget))
	allowed := make(map[int]bool, len(alive))
	for _, pid := range alive {
		allowed[pid] = true
	}
	verified := identities[:0]
	for _, identity := range identities {
		if allowed[identity.PID] {
			verified = append(verified, identity)
		} else {
			_ = identity.Close()
		}
	}
	return errors.Join(processReapResult(unverified), EnsureProcessIdentitiesDead(verified, timeout))
}

// EnsureProcessIdentitiesDead takes ownership of the captured identities.
// Unsupported platforms never signal a raw PID and return an error if the
// original process's death cannot be verified.
func EnsureProcessIdentitiesDead(identities []ProcessIdentity, timeout time.Duration) error {
	if len(identities) == 0 {
		return nil
	}
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	initialGrace := min(250*time.Millisecond, timeout)
	remaining := timeout - initialGrace
	termGrace := min(750*time.Millisecond, remaining)
	remaining -= termGrace
	return ReapProcessIdentities(identities, ProcessReapTiming{
		InitialGrace: initialGrace,
		TermGrace:    termGrace,
		KillWait:     remaining,
		PollInterval: 50 * time.Millisecond,
	})
}

func processReapResult(alive []int) error {
	alive = uniquePIDs(alive)
	if len(alive) == 0 {
		return nil
	}
	return fmt.Errorf("process reaping timed out; death unverified for captured PIDs %v", alive)
}

func killAndWaitResult(killErr, reapErr error, sessionExists bool) error {
	if !sessionExists {
		killErr = nil
	}
	return errors.Join(killErr, reapErr)
}

// pidLivenessState distinguishes established death from a failed probe.
//
// The third state exists because "the probe failed" is not "the process is
// gone": on Linux a live process owned by another UID answers EPERM, and Go
// preserves that errno. Reading it as death is how a reap reports success
// while a captured descendant is still running.
type pidLivenessState int

const (
	livenessAlive pidLivenessState = iota
	livenessDead
	livenessUnknown // the probe could not answer; existence was not disproved
)

// pidSignalZero is the kill(pid, 0) seam: tests inject EPERM and the other
// errnos rather than depending on a real pid owned by another UID.
var pidSignalZero = func(pid int) error {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return proc.Signal(syscall.Signal(0))
}

// pidLivenessOf classifies a pid by the result of kill(pid, 0).
//
// Dead is claimed only when absence is established (ESRCH / ErrProcessDone).
// EPERM and any errno we do not recognise leave the process unproven, never
// dead: the caller reports those as "death unverified" instead of success.
func pidLivenessOf(pid int) pidLivenessState {
	err := pidSignalZero(pid)
	switch {
	case err == nil:
		return livenessAlive
	case errors.Is(err, os.ErrProcessDone), errors.Is(err, syscall.ESRCH):
		return livenessDead
	default:
		// Includes EPERM (alive, another UID) and transient probe errors.
		return livenessUnknown
	}
}

// filterAliveOurProcesses returns the subset of `pids` that are still
// alive AND match one of our known-process binaries (PID reuse guard), plus
// the pids whose state could not be verified.
func filterAliveOurProcesses(pids []int, deadline time.Time) (alive, unverified []int) {
	for idx, pid := range pids {
		if pid <= 0 {
			continue
		}
		if !time.Now().Before(deadline) {
			// No budget left for a ps probe. Still distinguish dead from
			// alive with the cheap signal-0 check, so a short overall timeout
			// does not report an already-dead pid as "unverified" — and so a
			// pid we are not allowed to signal is not mistaken for one that
			// exited.
			for _, rest := range pids[idx:] {
				if rest <= 0 {
					continue
				}
				if pidLivenessOf(rest) != livenessDead {
					unverified = append(unverified, rest)
				}
			}
			break
		}
		switch pidLivenessOf(pid) {
		case livenessDead:
			continue
		case livenessUnknown:
			// EPERM means the process exists under another UID: it is not ours
			// to signal, but it also must not be recorded as dead.
			unverified = append(unverified, pid)
			continue
		}
		ours, probeErr := isOurProcessLooseWithin(pid, remainingBudget(deadline))
		if errors.Is(probeErr, errProbeTimeout) {
			// A probe that could not answer must never be read as "not ours":
			// dropping the pid here would let EnsurePIDsDead return success
			// while the process is still alive. Report it as unverified.
			respawnLog.Warn("process_probe_timeout",
				slog.Int("pid", pid),
				slog.String("error", probeErr.Error()))
			unverified = append(unverified, pid)
			continue
		}
		if !ours {
			continue
		}
		alive = append(alive, pid)
	}
	return alive, unverified
}

// isOurProcessLooseWithin checks the command allowlist for raw PID callers.
func isOurProcessLooseWithin(pid int, budget time.Duration) (bool, error) {
	// #nosec G204 -- "ps" is a fixed binary and the only varying arg is
	// strconv.Itoa(int), never external input.
	out, err := procProbeOutputWithin(budget, "ps", "-p", strconv.Itoa(pid), "-o", "comm=")
	if err != nil {
		if errors.Is(err, errProbeTimeout) {
			return false, err
		}
		return false, nil
	}
	name := strings.ToLower(strings.TrimSpace(string(out)))
	for _, known := range []string{"claude", "node", "zsh", "bash", "sh", "dash", "ash", "fish", "cat", "npm", "bun", "uv", "python", "sleep"} {
		if strings.Contains(name, known) {
			return true, nil
		}
	}
	return false, nil
}

// KillAndWait synchronously kills the captured tmux session and verifies its
// original process tree is dead. A same-named replacement is never targeted.
func (s *Session) KillAndWait() error {
	if pm := GetPipeManager(); pm != nil {
		pm.Disconnect(s.Name)
	}
	_ = os.Remove(s.LogFile())

	target, oldIdentities, identityErr := captureStableSessionProcessTreeFn(s)
	var treeErr error
	if identityErr != nil {
		respawnLog.Warn("pane_process_tree_probe_failed",
			slog.String("session", logging.SanitizeValue(s.TmuxName())),
			slog.String("error", identityErr.Error()))
	}
	if errors.Is(identityErr, errPaneTreeIncomplete) && target.PanePID > 0 {
		// A timed-out inventory is never proof of complete teardown.
		// Revalidate the known subset twice against the original immutable
		// pane before escalating it, and keep the discovery error even if
		// every process we could prove is successfully reaped.
		treeErr = identityErr
		oldIdentities, identityErr = captureStableProcessTree(func() ([]int, error) {
			root, pids, err := paneProcessTreeForPaneID(target.SocketName, target.PaneID)
			if err != nil && !errors.Is(err, errPaneTreeIncomplete) {
				return nil, err
			}
			if root != target.PanePID {
				return nil, errStableSessionTargetChanged
			}
			return pids, nil
		}, target.PanePID, errStableSessionTargetChanged)
	}
	if identityErr != nil {
		captureErr := fmt.Errorf("tmux: capture process identities before kill: %w", identityErr)
		probeTarget := s.Name
		if target.SessionID != "" {
			probeTarget = target.SessionID
		}
		if absent, resolvedErr := sessionAbsentAfterFailure(s.SocketName, probeTarget, captureErr); absent {
			return nil
		} else {
			return resolvedErr
		}
	}
	identitiesOwned := true
	defer func() {
		if identitiesOwned {
			CloseProcessIdentities(oldIdentities)
		}
	}()

	// The stable-ID conditional is bounded and executes the process proof and
	// kill in one tmux-server command queue on the captured socket.
	killErr := mutateStableSessionTarget(target, []string{"kill-session", "-t", target.SessionID})
	if killErr != nil {
		if !errors.Is(killErr, errStableSessionMutationIndeterminate) &&
			!errors.Is(killErr, errStableSessionTargetChanged) {
			return killErr
		}
		absent, resolvedErr := sessionAbsentAfterFailure(s.SocketName, target.SessionID, killErr)
		if !absent {
			return resolvedErr
		}
	}

	identitiesOwned = false
	reapErr := EnsureProcessIdentitiesDead(oldIdentities, 3*time.Second)
	return errors.Join(treeErr, killAndWaitResult(killErr, reapErr, killErr == nil))
}
