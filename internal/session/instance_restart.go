package session

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"al.essio.dev/pkg/shellescape"

	"github.com/asheshgoplani/agent-deck/internal/docker"
	"github.com/asheshgoplani/agent-deck/internal/logging"
	"github.com/asheshgoplani/agent-deck/internal/statedb"
	"github.com/asheshgoplani/agent-deck/internal/telemetry"
	"github.com/asheshgoplani/agent-deck/internal/tmux"
)

// ensureClaudeSessionIDFromDiskForRestart is the Restart()-path variant of
// ensureClaudeSessionIDFromDisk. Issue #956: custom-command Claude sessions
// (Tool=claude with a wrapper Command) bypass happy-path session-id capture,
// and if no hook ever propagated CLAUDE_SESSION_ID back to the Instance the
// ClaudeSessionID field stays empty even after a real conversation has
// written a JSONL transcript to disk. On Restart() the fallback recreate
// branch then re-spawns the wrapper without `--resume`, dropping history.
//
// Start()'s prelude (ensureClaudeSessionIDFromDisk) refuses to discover for
// instances with ClaudeDetectedAt==zero (issue #608) so a brand-new spawn
// does not adopt another session's history from the same project directory.
// Restart() implies the instance previously ran — the tmux session existed
// and (in the bug scenario) had a live Claude conversation — so the gate
// is safe to bypass here. ClaudeDetectedAt is then stamped so subsequent
// callers (status refresh, persistence) see a consistent capture time.
func (i *Instance) ensureClaudeSessionIDFromDiskForRestart() {
	// Issue #1147: an explicit `--session-id <uuid>` in i.Command is the
	// user's authoritative declaration of WHICH conversation this session
	// owns. In multi-session-per-cwd setups (5 tenant sessions sharing one
	// project dir, each with its own --session-id), the pre-#1147
	// disk-discovery walk picks the newest sibling JSONL by mtime and
	// silently hijacks every sibling's id onto whichever transcript was
	// written last. The dup-sweeper then kills 4 of 5 sessions for
	// sharing a CLAUDE_SESSION_ID. Adopting the explicit id BEFORE the
	// non-empty short-circuit ensures it also corrects a previously-
	// hijacked id from an earlier buggy run.
	// Issue #1851: a remote session's conversation lives on the remote host, so
	// a local ~/.claude/projects lookup can never be right for it. Without this
	// bail-out the walk below scans the CONTROLLER's projects dir — keyed on
	// ProjectPath, which for an --ssh session is only a local placeholder
	// defaulting to the controller's cwd — and adopts whichever LOCAL session
	// wrote last. restart() then calls sweepDuplicateToolSessions(), which kills
	// the local tmux session that legitimately owns that conversation.
	//
	// A remote session's local ClaudeSessionID is essentially always empty
	// (SyncSessionIDsToTmux only writes the tmux var when the id is already
	// non-empty), so every remote restart reaches this point.
	if !i.TranscriptIsResolvableLocally() {
		sessionLog.Info("resume: skipped reason=remote_session",
			slog.String("instance_id", i.ID),
			slog.String("ssh_host", i.SSHHost),
			slog.String("ssh_remote_path", i.SSHRemotePath),
			slog.String("reason", "jsonl_discovery_restart_remote_skip"))
		return
	}
	if i.adoptExplicitClaudeSessionID("session_id_flag_explicit_restart") {
		return
	}
	if i.ClaudeSessionID != "" {
		return
	}
	lookupPath := i.EffectiveWorkingDir()
	uuid, found := discoverLatestClaudeJSONLForInstance(i, lookupPath)
	if !found {
		return
	}
	// #1815: see ensureClaudeSessionIDFromDisk — a discovered id is a hint,
	// not proof of ownership, and must not authorize --resume.
	i.adoptDiscoveredClaudeSessionID(uuid)
	if i.ClaudeDetectedAt.IsZero() {
		i.ClaudeDetectedAt = time.Now()
	}
	safeUUID := logging.SanitizeValue(uuid)
	sessionLog.Info("resume: id="+safeUUID+" reason=jsonl_discovery_restart",
		slog.String("instance_id", logging.SanitizeValue(i.ID)),
		slog.String("claude_session_id", safeUUID),
		slog.String("path", logging.SanitizeValue(lookupPath)),
		slog.String("reason", "jsonl_discovery_restart"))
}

// clearSessionBindingForFreshStart drops the conversation bindings a fresh
// restart must not resume. It writes under i.mu, as restoreFresh puts them
// back: the restart holds the spawn lock, not i.mu, and every status pass
// observes the active binding under i.mu alone
// (captureActiveRuntimeBindingObservation).
func (i *Instance) clearSessionBindingForFreshStart() error {
	// Discovery and explicit choices take antigravitySyncMu before i.mu.
	// Superseding the live conversation also reads the wrapper under i.mu.
	if i.GetToolThreadSafe() == "antigravity" {
		i.antigravitySyncMu.Lock()
		defer i.antigravitySyncMu.Unlock()
		if err := i.supersedeAntigravityConversation(); err != nil {
			return err
		}
	}

	i.mu.Lock()
	if IsClaudeCompatible(i.Tool) {
		i.ClaudeSessionID = ""
		i.ClaudeDetectedAt = time.Time{}
	}

	if i.Tool == "gemini" {
		i.GeminiSessionID = ""
		i.GeminiDetectedAt = time.Time{}
	}

	if i.Tool == "opencode" {
		i.OpenCodeSessionID = ""
		i.OpenCodeDetectedAt = time.Time{}
		i.OpenCodeStartedAt = 0
		i.lastOpenCodeScanAt = time.Time{}
	}

	if i.Tool == "codex" {
		i.CodexSessionID = ""
		i.CodexDetectedAt = time.Time{}
		i.CodexStartedAt = 0
		i.lastCodexScanAt = time.Time{}
		i.pendingCodexRestartWarning = ""
	}

	if i.Tool == "copilot" {
		i.CopilotSessionID = ""
		i.CopilotDetectedAt = time.Time{}
		i.CopilotStartedAt = 0
	}

	var antigravityTmux *tmux.Session
	var hadAntigravityBinding bool
	if i.Tool == "antigravity" {
		// Drop the binding, its timestamp and the launch-recorded tmux env so
		// a fresh restart opens a new conversation instead of resuming the old.
		hadAntigravityBinding = i.AntigravitySessionID != ""
		i.AntigravitySessionID = ""
		i.AntigravityDetectedAt = time.Time{}
		i.lastAntigravityLiveProbeAt = time.Time{}
		i.antigravityForkParentID = ""
		i.antigravityPendingID = ""
		i.antigravityPendingAt = time.Time{}
		i.antigravityBindingPending = false
		i.antigravitySessionCleared = true
		antigravityTmux = i.tmuxSession
	}

	if i.Tool == "devin" {
		// Drop the recorded resume ID so the next launch starts a new devin
		// session; its sessions.db row is captured by detection after spawn.
		i.mu.Unlock()
		return i.clearDevinBinding()
	}

	if i.Tool == "hermes" {
		// Drop the recorded resume ID so the next launch starts a new session;
		// its first hook event records the new id.
		i.HermesSessionID = ""
		i.hermesBoundAt = time.Time{}
		i.hermesLastRejected = ""
		i.persistHermesSessionBinding("")
		i.clearHermesOwnedSessionID()
	}

	if i.Tool == "kimi" {
		i.KimiSessionID = ""
		i.kimiBoundAt = time.Time{}
		i.persistKimiSessionBindingLocked("", time.Unix(0, 0))
		i.clearKimiOwnedSessionID()
	}

	if i.Tool == "deepseek" {
		// Same contract as hermes: drop the discovered resume ID so the next
		// launch boots a new dsh session instead of reopening the old one.
		//
		// DeepSeekTask is deliberately KEPT. It is not a conversation binding —
		// it is the invocation itself for a one-shot, and a "fresh" restart of
		// `dsh --profile headless "<task>"` still means running that task in a
		// new session. Clearing it here would turn fresh-restart into an
		// unlaunchable command (PR #1942 review, P1c).
		i.DeepSeekSessionID = ""
	}

	// Custom [tools.*]: drop any persisted conversation so a deliberate
	// fresh start does not re-attach resume after reboot. Flag the clear so
	// a subsequent SaveWithGroups writes explicit empty (sticky-safe) even
	// when statedb.GetGlobal() is nil (CLI paths).
	clearGeneric := i.GenericSessionID != "" || !i.GenericDetectedAt.IsZero() || i.genericSessionIDCleared ||
		i.GenericSessionTool != "" || i.GenericSessionCommand != "" || i.GenericSessionLocation != ""
	cleared := i.GenericSessionID
	if clearGeneric {
		i.GenericSessionID = ""
		i.GenericDetectedAt = time.Time{}
		i.GenericSessionTool = ""
		i.GenericSessionCommand = ""
		i.GenericSessionLocation = ""
		i.genericSessionIDCleared = true
	}
	i.mu.Unlock()

	if antigravityTmux != nil {
		_ = antigravityTmux.UnsetEnvironment("ANTIGRAVITY_SESSION_ID")
	}
	if hadAntigravityBinding {
		i.persistAntigravitySessionBinding("", time.Time{})
	}

	if !clearGeneric {
		return nil
	}
	// The flag above means a later save re-applies this clear, so the
	// outcome is eventually right either way — but a write that keeps
	// failing on a data path would otherwise never be visible, and
	// this one deletes a binding the operator asked to be rid of.
	if err := i.withOwningStateDB(func(db *statedb.StateDB) error {
		return db.WriteGenericSessionBinding(i.ID, "", "", "", "", time.Time{})
	}); !errors.Is(err, errNoStateDB) {
		i.setGenericSessionPersistError(err)
		if err != nil {
			sessionLog.Warn("generic_session_clear_persist_failed",
				slog.String("instance_id", logging.SanitizeValue(i.ID)),
				slog.String("tool", logging.SanitizeValue(i.Tool)),
				slog.String("session_id_fingerprint", fingerprintSessionID(cleared)),
				slog.String("error", logging.SanitizeValue(err.Error())))
		}
	}
	return nil
}

func (i *Instance) recreateTmuxSession() {
	// Issue #663: multi-repo sessions must cwd into MultiRepoTempDir, not
	// ProjectPath (which is a symlink into that parent dir). Delegates to
	// EffectiveWorkingDir so single-repo sessions keep using ProjectPath.
	next := tmux.NewSession(i.Title, i.EffectiveWorkingDir())
	next.GroupPath = i.GroupPath
	// Preserve the socket the instance was originally created on (issue
	// #687). A restart/respawn cycle must NOT silently relocate the session
	// to the current default socket — that would strand the old tmux pane
	// on the stored socket and create an invisible duplicate on the new
	// one.
	next.SocketName = i.TmuxSocketName
	next.InstanceID = i.ID
	applyTmuxSessionSettings(next)
	// Published only once fully configured, in one step with the old
	// object's retirement.
	i.rebindTmuxSession(next)
}

// restoreTmuxBindingOnFailure puts the pre-recreate tmux session back onto
// the instance when it still names a live session. The recreate path swaps
// i.tmuxSession — and with it the name every later save persists — before
// the replacement session is proven to exist, so a spawn that fails (or a
// spawn subprocess killed externally before tmux ever ran) would otherwise
// leave this instance bound to a name nothing answers on while the old
// pane is still alive. Pointing back at the surviving session keeps the
// pane attachable; a provably dead previous session is not restored.
//
// The verdict comes from ProbeExists, not Exists: a positive activity cache
// can still describe a session we killed moments ago, and a completed
// "session gone" probe is authoritative — while an inconclusive one (the
// probe process itself was killed) errs toward the old binding, exactly the
// reading that keeps the surviving pane reachable.
//
// Two cases never restore, whatever the old-name probe says:
//   - prevKilled: the restart's own Kill() of the old session succeeded, so
//     an inconclusive probe of that name must not resurrect it.
//   - the replacement session exists: Start() can fail after new-session
//     already ran (a later step such as send-keys), and rebinding then would
//     leave the running replacement pane with nothing pointing at it.
func (i *Instance) restoreTmuxBindingOnFailure(prevTmux *tmux.Session, prevKilled bool) {
	if prevTmux == nil || prevTmux == i.tmuxSession {
		return
	}
	if prevKilled {
		mcpLog.Info("restart_binding_restore_skipped",
			slog.String("session_name", prevTmux.Name),
			slog.String("reason", "old_session_killed"))
		return
	}
	if cur := i.tmuxSession; cur != nil {
		if exists, probeErr := cur.ProbeExists(); exists && probeErr == nil {
			mcpLog.Info("restart_binding_restore_skipped",
				slog.String("session_name", prevTmux.Name),
				slog.String("reason", "replacement_exists"))
			return
		}
	}
	if exists, probeErr := prevTmux.ProbeExists(); !exists && probeErr == nil {
		return
	}
	mcpLog.Info("restart_binding_restored",
		slog.String("session_name", prevTmux.Name))
	// The probes above stay outside Instance.mu; only the swap takes it.
	i.rebindTmuxSession(prevTmux)
}

// testHookBeforeTmuxRebind, when set by a test, runs in rebindTmuxSession
// just before it takes Instance.mu.
var testHookBeforeTmuxRebind func()

// rebindTmuxSession binds the instance to next, a fully configured tmux
// session object, and retires the one it drops in the same step under
// Instance.mu. A visit or observed row samples the binding and its revision
// together under Instance.mu, so it decides either on the old object at a
// revision before its retirement (its mark write or commit is then
// rejected) or on next. It can never pair the old object with a revision
// taken after the retirement, which would let it land on the dropped object
// and stamp the rebound instance. Caller must not hold Instance.mu; nothing
// here runs tmux I/O.
func (i *Instance) rebindTmuxSession(next *tmux.Session) {
	if testHookBeforeTmuxRebind != nil {
		testHookBeforeTmuxRebind()
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	retireTmuxBinding(i.tmuxSession)
	i.tmuxSession = next
}

// retireTmuxBinding moves the seen revision of a tmux session object the
// instance is about to drop for another: a visit or observed row decided
// against it is rejected at its mark write or commit instead of landing on
// the old object and stamping the rebound instance. Called from
// rebindTmuxSession under Instance.mu, together with the pointer swap.
func retireTmuxBinding(old *tmux.Session) {
	if old != nil {
		old.BumpAckLifecycle()
	}
}

func (i *Instance) prepareRestartMCPConfig() {
	// Clear flag immediately to prevent it staying set if restart fails.
	skipRegen := i.SkipMCPRegenerate
	i.SkipMCPRegenerate = false

	if IsClaudeCompatible(i.Tool) && !skipRegen {
		if err := i.regenerateMCPConfig(); err != nil {
			mcpLog.Warn("mcp_config_regen_failed", slog.String("error", err.Error()))
		}
	} else if skipRegen {
		mcpLog.Debug("mcp_regen_skipped", slog.String("reason", "flag_set_by_apply"))
	}
}

// ServiceUnitOwnership snapshots the evidence needed to decide whether
// this instance may retire its transient systemd-user service unit
// (issue #1721). MUST be called BEFORE teardown: it reads the pid of the
// tmux server generation this session belongs to, which is unobservable
// once the session is killed.
//
// Returns a zero value (which always skips the stop) when the instance has
// no tmux session.
func (i *Instance) ServiceUnitOwnership() tmux.ServiceUnitOwnership {
	if i.tmuxSession == nil || i.checkRecoveredTmuxOwnership() != nil {
		return tmux.ServiceUnitOwnership{}
	}
	return i.tmuxSession.ServiceUnitOwnership()
}

// RetireServiceUnit stops + resets-failed the transient systemd-user
// service unit associated with this instance's tmux server (if
// LaunchAs=service was used) — but ONLY when `own` proves this session was
// its exclusive owner. Intended for the remove/delete code path ONLY —
// NOT for restart, which needs the unit to persist so it can re-spawn tmux.
//
// `own` must come from ServiceUnitOwnership() called BEFORE teardown. The
// returned decision reports whether the unit was stopped and why (see the
// tmux.UnitStop* reasons); a skip is never an error — leaving a transient
// unit behind is recoverable, killing a sibling session is not.
func (i *Instance) RetireServiceUnit(own tmux.ServiceUnitOwnership) tmux.ServiceUnitDecision {
	return tmux.StopServiceUnitOwned(own)
}

// Kill terminates the tmux session and cleans up sandbox container if present.
func (i *Instance) Kill() error {
	return i.KillCaptured(i.CaptureRuntimeSelection())
}

// KillAndWait is the synchronous companion to Kill. It performs the
// same teardown AND blocks until the pane process tree has been
// verified dead (SIGTERM → SIGKILL escalation inline, not in a
// background goroutine). Callers in short-lived CLI processes
// (`agent-deck remove`, `agent-deck session remove`) MUST use this
// variant — see issue #59 (v1.7.68). The TUI and web callers can
// keep using Kill for the non-blocking path.
func (i *Instance) KillAndWait() error {
	return i.KillAndWaitCaptured(i.CaptureRuntimeSelection())
}

var (
	deleteInstanceIfRuntimeFn = func(db *statedb.StateDB, expected statedb.RuntimeState, incarnation string) error {
		return db.DeleteInstanceIfRuntime(expected, incarnation)
	}
	completeDeletedRuntimeDestructionFn = func(db *statedb.StateDB, expected statedb.RuntimeState, incarnation string) (statedb.RuntimeState, error) {
		return db.CompleteRuntimeDestruction(expected, incarnation, string(StatusStopped))
	}
)

func (i *Instance) killInternal(selection RuntimeSelection, sync, deleteRow, terminate bool, result *statedb.RuntimeState) error {
	return i.killInternalWithCleanup(selection, sync, deleteRow, terminate, result, nil)
}

func (i *Instance) killInternalWithCleanup(selection RuntimeSelection, sync, deleteRow, terminate bool, result *statedb.RuntimeState, beforeDelete func()) error {
	expected := selection.State
	if expected.InstanceID == "" || expected.InstanceID != i.ID {
		return statedb.ErrRuntimeGenerationConflict
	}
	release, err := acquireInstanceSpawnLock(expected.InstanceID)
	if err != nil {
		return err
	}
	defer release()
	err = i.killInternalLocked(selection, sync, deleteRow, terminate, result, beforeDelete)
	if err == nil && deleteRow {
		if db := i.restartPersistenceDB(); db != nil && db.Path() != "" {
			if cleanupErr := cleanupImageUploads(filepath.Dir(db.Path()), expected.InstanceID); cleanupErr != nil {
				sessionLog.Warn("image_upload_cleanup_failed", slog.String("id", expected.InstanceID), slog.String("error", cleanupErr.Error()))
			}
		}
		if cleanupErr := pruneHookArtifacts(expected.InstanceID); cleanupErr != nil {
			sessionLog.Warn("hook_cleanup_failed", slog.String("id", expected.InstanceID), slog.String("error", cleanupErr.Error()))
		}
	}
	return err
}

// killInternalLocked is killInternal after the per-instance lifecycle lock has
// been acquired. Composite transitions use it to keep one authority across the
// stop, their metadata mutation, and the replacement spawn.
func (i *Instance) killInternalLocked(selection RuntimeSelection, sync, deleteRow, terminate bool, result *statedb.RuntimeState, beforeDelete func()) error {
	expected := selection.State
	originalStatus := selection.State.Status
	db := i.restartPersistenceDB()
	versioned := false
	if db != nil {
		durable, found, readErr := db.ReadRuntimeState(i.ID)
		if readErr != nil {
			return readErr
		}
		if found && statedb.IsRuntimeDestructionReserved(durable) {
			// The reservation was published only after the then-current writers
			// passed the compatibility fence. Recover it before considering a
			// legacy writer that registered later, or that late writer could strand
			// the private marker forever.
			reconciled, reconcileErr := i.reconcileRuntimeLocked(
				db, durable, selection.Incarnation)
			if reconcileErr != nil {
				return reconcileErr
			}
			durable = reconciled.State
		}
		if err := db.RequireRuntimeWriterCompatibility(); err != nil {
			return err
		}
		if found {
			if !sameDestructiveRuntime(durable, expected) {
				return destructiveRuntimeConflict(durable, expected)
			}
			versioned = true
		}
	}
	if err := i.validateRuntimeSelection(db, selection, versioned); err != nil {
		return err
	}
	if !terminate {
		if !deleteRow {
			return nil
		}
		if beforeDelete != nil {
			beforeDelete()
		}
		if versioned {
			return db.DeleteInstanceIfRuntime(expected, selection.Incarnation)
		}
		return nil
	}
	operation := destroyForStop
	if deleteRow {
		operation = destroyForDelete
	}
	candidate, err := i.captureDestructiveRuntimeCandidateLocked(
		db, operation, expected, selection.Incarnation, versioned)
	if err != nil {
		return err
	}
	if err := i.checkRecoveredTmuxOwnership(); err != nil {
		return err
	}
	// #1580/#1775: supersede any in-flight fast-death watcher BEFORE the tmux
	// kill (not after). watchForFastDeath only writes a SpawnFailureRecord /
	// lifecycle event on an iteration whose gen check passes; bumping here
	// first closes that window so a deliberate stop/kill can never be
	// observed by the watcher as a "fast death" mid-teardown — including the
	// up-to-3s KillAndWait escalation below, which used to run entirely
	// inside the stale-gen window.
	if versioned {
		claimed, reserveErr := db.ReserveRuntimeDestruction(expected, selection.Incarnation)
		if reserveErr != nil {
			return reserveErr
		}
		expected = claimed
		runtimeDestructionReservedFn(claimed)
	}

	// Recheck at the last possible point before the physical mutation. The
	// cross-process lock prevents generation replacement until teardown returns;
	// the captured tuple prevents this delayed caller from substituting whatever
	// tmux pointer happens to be on i now.
	currentSelection := selection
	currentSelection.State = expected
	if err := i.validateRuntimeSelection(db, currentSelection, versioned); err != nil {
		if versioned {
			if restored, restoreErr := db.CompleteRuntimeDestruction(expected, selection.Incarnation, originalStatus); restoreErr == nil {
				i.adoptRuntimeState(restored)
			} else {
				return fmt.Errorf("runtime selection changed: %v; failed to release runtime reservation: %w", err, restoreErr)
			}
		}
		return err
	}
	i.bumpSpawnGenAndBarrier()

	// Issue #965 wiring (PR #1000 follow-up): discover descendants only after
	// the final durable check. Keep them local until the atomic stable-identity
	// kill succeeds; a rejected replacement must not inherit their cleanup.
	var discoveredChildren []tmux.ProcessIdentity
	var tmuxErr error
	if candidate != nil {
		discoveredChildren, tmuxErr = discoverCapturedRuntimeChildrenFn(i, *candidate)
		if tmuxErr == nil {
			tmuxErr = i.terminateCapturedRuntime(expected, *candidate, sync)
		}
	}
	if tmuxErr != nil {
		tmux.CloseProcessIdentities(discoveredChildren)
		if versioned {
			if restored, restoreErr := db.CompleteRuntimeDestruction(expected, selection.Incarnation, originalStatus); restoreErr == nil {
				i.adoptRuntimeState(restored)
			} else {
				return fmt.Errorf("failed to kill tmux session: %v; failed to release runtime reservation: %w", tmuxErr, restoreErr)
			}
		}
		return fmt.Errorf("failed to kill tmux session: %w", tmuxErr)
	}
	for _, identity := range discoveredChildren {
		i.RegisterMCPChildIdentity(identity)
	}
	if tool := i.GetToolThreadSafe(); tool == "hermes" || tool == "kimi" {
		i.clearHermesHookArtifacts()
	}

	// Reap tracked MCP child PIDs after the exact tmux target has been killed.
	// Stdio MCP children can detach from the tmux process group, so the explicit
	// reap remains necessary even though the tmux terminator captures its tree.
	i.reapTrackedMCPChildren()
	// (gen was already bumped before the tmux kill — see the comment above for
	// why it must happen first, not here.)

	// Clean up the sandbox container only after the exact runtime kill succeeds
	// (and only if its name matches our prefix convention).
	if i.SandboxContainer != "" && docker.IsManagedContainer(i.SandboxContainer) {
		dockerCfg := GetDockerSettings()
		if dockerCfg.GetAutoCleanup() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			ctr := docker.FromName(i.SandboxContainer)
			// Force remove, ignore errors.
			if ctr.Remove(ctx, true) == nil {
				removeSandboxSeedDir(i.SandboxContainer)
			}
			i.SandboxContainer = ""
		} else {
			sessionLog.Info("sandbox_container_kept", slog.String("container", i.SandboxContainer))
		}
	}

	// The sandbox credential file (seeded once from the macOS Keychain) is
	// deliberately kept across teardown: it is the containers' own OAuth
	// refresh chain, and re-seeding it from the Keychain on the next start
	// would fork the host's chain again (#2153).
	if i.IsSandboxed() {
		// Tear down the per-instance scoped hook bridge dir (…/hooks/sandbox/<id>).
		// Each ended sandbox session otherwise leaks a directory AND (on Linux) an
		// fsnotify inotify watch held by the notify-daemon's StatusFileWatcher →
		// watch exhaustion on long-lived hosts. Removing the dir on disk also makes
		// the kernel auto-drop that watch (IN_IGNORED). Skip when the container is
		// intentionally kept (auto-cleanup off): it still has the dir bind-mounted.
		// Follow-up: an explicit watcher.Remove() from here would require threading
		// the daemon's StatusFileWatcher into the session-end lifecycle (it is not
		// reachable from this layer), so we rely on the on-delete auto-drop.
		if i.ID != "" && GetDockerSettings().GetAutoCleanup() {
			scopedDir := filepath.Join(GetHooksDir(), "sandbox", i.ID)
			if err := os.RemoveAll(scopedDir); err != nil {
				sessionLog.Debug("sandbox_hook_dir_cleanup_failed",
					slog.String("instance", i.ID),
					slog.String("dir", scopedDir),
					slog.String("error", err.Error()),
				)
			}
		}
	}

	// #1873: reap whatever the spawn-time ownership receipt still owns, then
	// clear it. tmux teardown does not reach a tree that has already escaped
	// the pane — that is the whole report — and a deliberate stop is exactly
	// the intent that authorises terminating this session's processes. Only
	// identity-matched processes are signalled; anything unverifiable is left
	// alone and the receipt is kept so it stays visible.
	i.clearOwnershipAfterTeardown(sync)

	// An asynchronous Kill only starts process reaping in the background, so
	// it must not remove the active generation while a delayed flush can still
	// write through it. KillAndWait is the only lifecycle path here that has
	// synchronously completed tmux's process-tree reaping; even then preserve
	// generations when the tmux operation failed or was indeterminate.
	if sync && tmuxErr == nil {
		i.CleanupWorkerScratchConfigDir()
	}

	if deleteRow {
		if beforeDelete != nil {
			beforeDelete()
		}
		if versioned {
			if deletionErr := deleteInstanceIfRuntimeFn(db, expected, selection.Incarnation); deletionErr != nil {
				completed, releaseErr := completeDeletedRuntimeDestructionFn(db, expected, selection.Incarnation)
				if releaseErr != nil {
					return errors.Join(deletionErr, fmt.Errorf("failed to release runtime destruction reservation: %w", releaseErr))
				}
				i.adoptRuntimeState(completed)
				return deletionErr
			}
		} else if err := i.validateRuntimeSelection(db, currentSelection, false); err != nil {
			return err
		}
		return nil
	}
	if versioned {
		completed, persistErr := db.CompleteRuntimeDestruction(expected, selection.Incarnation, string(StatusStopped))
		if persistErr != nil {
			return persistErr
		}
		expected = completed
	} else {
		expected.Status = string(StatusStopped)
	}
	i.mu.Lock()
	if i.RuntimeGeneration == expected.Generation {
		i.Status = StatusStopped
		i.bumpAckLifecycleLocked()
		i.StatusRevision = expected.StatusRevision
		// A deliberate stop releases an auth hold; the next start is an
		// explicit user action.
		i.clearAuthHoldLocked()
	}
	i.mu.Unlock()
	captureRuntimeResult(result, expected)
	return nil
}

// Restart restarts the Claude session
// For Claude sessions with known ID: sends Ctrl+C twice and resume command to existing session
// For dead sessions or unknown ID: recreates the tmux session
//
// Concurrent callers serialize through physical transition authority. A
// caller that observed an older generation adopts the durable winner without
// stamping, spawning, persisting, or sweeping.
func (i *Instance) Restart() error {
	return i.restartRecorded(nil, nil, "")
}

// RestartFrom records the restart telemetry from the specified surface.
func (i *Instance) RestartFrom(sf telemetry.Surface) error {
	return i.restartRecorded(nil, nil, sf)
}

// RestartWithEnv restarts the session with one-shot environment overrides.
// The values apply to the replacement process only and are not persisted in
// the Instance or tmux session environment for future restarts.
func (i *Instance) RestartWithEnv(env map[string]string) error {
	return i.restartWithEnv(env, nil)
}

func (i *Instance) restartWithEnv(env map[string]string, result *statedb.RuntimeState) error {
	for key := range env {
		if !IsValidEnvKey(key) {
			return fmt.Errorf("invalid environment variable name (%s, %d bytes)", EnvKeyRejectReason(key), len(key))
		}
	}
	return i.restartRecorded(env, result, "")
}

// restartRecorded restarts and records session.end(restart) once the
// replacement is live: on success, and on a partial success, which every
// caller adopts as completed. A lock loser that adopted the winner replaced
// nothing and records nothing.
func (i *Instance) restartRecorded(env map[string]string, result *statedb.RuntimeState, sf telemetry.Surface) error {
	// An old recovered copy must not respawn, recreate or restamp another
	// profile's live tmux session (#3270).
	if err := i.checkRecoveredTmuxOwnership(); err != nil {
		return fmt.Errorf("refusing to restart %q: %w", i.Title, err)
	}
	// The old process's exit and the resumed one's boot are not turns: leave
	// a token first, so the parent gets no false completion (#2792,
	// restart_resume.go).
	// The pane pid before the restart and when it began, for the process
	// swap recorded on success (#3264).
	swapFrom, swapAt := instancePanePID(i), time.Now()
	noteRestartToken(i, swapAt)
	queued := i.leftQueue()
	fresh, hadFresh := readFreshStartToken(i.ID)
	adopted, err := i.restart(env, false, result)
	i.launchesFresh.Store(false)
	live := err == nil || IsRestartPartialSuccess(err)
	if !live {
		clearRestartToken(i.ID)
	} else {
		markRestartSpawned(i, time.Now())
		recordRestartSwap(i, swapFrom, swapAt)
		// A resuming restart leaves no fresh-start token (#2954,
		// fresh_start.go): its boot is the restart's to judge. Nor does what
		// the resume builder noted. (RestartFresh, a new conversation, gets
		// one where it spawns, in restartWithTransition.) Only the token read
		// before, and only when this restart spawned: a concurrent start
		// whose runtime this restart adopted keeps its own, written before or
		// after that read.
		if hadFresh && !adopted {
			spendFreshStartToken(i.ID, fresh)
		}
	}
	if !adopted && live {
		i.RecordTelemetryEndFrom(telemetry.EndRestart, sf)
		// A restart of a queued session takes it off the queue: its brief is
		// delivered now, not left for a later start to type into a
		// conversation that has moved on.
		if queued {
			i.takeOffQueueAfterStart()
		}
	}
	return err
}

// restart reports adopted when it returned a concurrent winner's runtime
// without stopping or spawning anything.
func (i *Instance) restart(env map[string]string, fresh bool, result *statedb.RuntimeState) (adopted bool, err error) {
	transition, winner, transitionErr := i.beginRuntimeTransition(fresh)
	if transitionErr != nil {
		return false, transitionErr
	}
	if winner != nil {
		captureRuntimeResult(result, *winner)
		return true, nil
	}
	defer transition.close()
	return false, i.restartWithTransition(transition, env, result)
}

// restartWithTransition performs the physical replacement after its caller has
// acquired per-instance transition authority. It never releases that authority.
func (i *Instance) restartWithTransition(transition *runtimeTransitionAuthority, env map[string]string, result *statedb.RuntimeState) (err error) {
	if err := i.ValidateAccount(); err != nil {
		return err
	}
	// Secret launch env files built for this spawn: removed at once when it
	// fails, handed to the tmux server for a timed delete when it succeeds
	// (the spawn lock is held, so no other start of this instance uses them).
	defer func() { i.finishSecretLaunchEnvFiles(err) }()
	// #1873: the case this issue reports IS a restart — a pane that died during
	// startup, a wrapped tree that escaped it, and a later legitimate restart
	// that spawns a second one. The gate runs before the generation bump and
	// before any tmux work, so a refusal changes nothing at all: no kill, no
	// respawn, no signal, and the receipt left intact for inspection.
	if err := i.guardOwnedProcessesBeforeSpawn("restart"); err != nil {
		return err
	}
	ownershipCommand := i.Command
	// Supersede the previous watcher before fresh bindings are cleared.
	i.bumpSpawnGenAndBarrier()
	// A fresh restart rotates the Hermes hook generation before it clears the
	// recorded id: a late hook from the old process then fails the generation
	// check instead of writing its id back.
	hermesSeeded := false
	if i.Tool == "hermes" && transition.fresh {
		if _, err := i.seedHermesHookGeneration("starting", false); err != nil {
			return fmt.Errorf("seed hermes fresh restart generation: %w", err)
		}
		hermesSeeded = true
	}
	if err := transition.prepareFresh(i); err != nil {
		return fmt.Errorf("clearing the discarded Devin session binding: %w", err)
	}
	// Every successful branch below represents a new physical runtime. Publish
	// the complete tuple once, after the branch succeeds and while the
	// cross-process spawn lock is still held.
	defer func() {
		if err != nil {
			transition.restoreFresh(i)
			return
		}
		// Capture the physical replacement before a failed CAS can adopt a
		// different durable winner into this Instance.
		if transition.fresh && IsClaudeCompatible(i.Tool) && persistedClaudeSessionCommand(i.Command) {
			// Do not re-adopt the discarded conversation on the next start.
			i.Command = "claude"
			i.IsForkAwaitingStart = false
		}
		i.commitOwnershipAfterRestart(ownershipCommand)
		candidate, plan, committed, persistErr := i.commitPhysicalRuntime(transition)
		if spawnedRuntimeGone(persistErr) {
			transition.keepCanonicalRuntime(i)
			captureRuntimeResult(result, transition.expected)
			return
		}
		captureRuntimeResult(result, candidate)
		if persistErr != nil {
			err = &RestartPartialSuccessError{
				InstanceID: i.ID, Operation: "restart", Runtime: candidate, BindingPlan: plan, LaunchDecision: transition.launchDecision,
				NeedsReconciliation: !committed, Err: persistErr,
			}
			return
		}
		// Record the launch only after its exact runtime has been committed.
		i.recordRestartOutcome(candidate, transition.incarnation)
		runtimeDuplicateSweepFn(i, transition.expected.TmuxSocketName)
		i.recoverConductorAfterSpawn()
	}()

	var validatedDeepSeekRestartCommand string
	if i.Tool == "deepseek" {
		if !transition.fresh {
			i.refreshDeepSeekSessionID()
		}
		validatedDeepSeekRestartCommand, err = i.deepSeekRestartCommand()
		if err != nil {
			return err
		}
	}

	if len(env) > 0 {
		i.restartEnv = make(map[string]string, len(env))
		for key, value := range env {
			i.restartEnv[key] = value
		}
		defer func() { i.restartEnv = nil }()
	}
	// Generation publication is the restart invalidation boundary. Commit it
	// before any signal/kill reaches the old process, so its delayed hooks
	// cannot overwrite the replacement's starting seed.
	if (i.Tool == "hermes" || i.Tool == "kimi") && !hermesSeeded {
		if _, err := i.seedHermesHookGeneration("starting", false); err != nil {
			return fmt.Errorf("seed %s restart generation: %w", i.Tool, err)
		}
	}

	mcpLog.Debug(
		"restart_called",
		slog.String("tool", i.Tool),
		slog.String("claude_session_id", i.ClaudeSessionID),
		slog.Bool("tmux_session", i.tmuxSession != nil),
		slog.Bool("tmux_exists", i.tmuxSession != nil && i.tmuxSession.Exists()),
	)

	// Regenerate .mcp.json before restart to use socket pool if available.
	// Skip if MCP dialog just wrote the config (avoids race condition).
	i.prepareRestartMCPConfig()

	// Regenerate worker-scratch CLAUDE_CONFIG_DIR before restart so
	// changes to Instance.Plugins (added/removed via TUI Plugin Manager
	// or `agent-deck plugin attach/detach`) propagate into the scratch
	// settings.json before claude re-reads it. Without this, the
	// respawn-pane fast path below uses the OLD scratch and claude
	// sees the plugin enablement state from session creation, not the
	// current state. Same call as Start()/recreate paths — idempotent
	// per (sourceProfileDir, plugins-set) and best-effort on failure.
	i.prepareWorkerScratchConfigDirForSpawn()
	if transition.fresh {
		goto fallbackRecreate
	}

	// Issue #956: custom-command Claude sessions whose hooks never fired
	// (or whose wrapper script overrode CLAUDE_CONFIG_DIR) arrive at
	// Restart() with empty ClaudeSessionID even when the live conversation
	// wrote a JSONL to disk. Without this prelude the fallback recreate
	// path below dispatches through buildClaudeCommand(i.Command), re-runs
	// the wrapper fresh, and silently drops chat history. Discovery here
	// populates ClaudeSessionID so the respawn-pane fast path
	// (buildClaudeResumeCommand) engages and emits `claude --resume <uuid>`.
	// Mirrors Start()'s ensureClaudeSessionIDFromDisk but bypasses the
	// #608 brand-new-session gate — Restart() implies the instance ran.
	if IsClaudeCompatible(i.Tool) && i.ClaudeSessionID == "" {
		i.ensureClaudeSessionIDFromDiskForRestart()
	}

	// If Claude session with known ID AND tmux session exists, use respawn-pane.
	if IsClaudeCompatible(i.Tool) && i.ClaudeSessionID != "" && i.tmuxSession != nil && i.tmuxSession.Exists() {
		// A known-ID restart resumes straight to `claude --resume <uuid>`
		// without passing through the Start-path prelude. If the live
		// <id>.jsonl was lost to the #1533 account-switch bug but an
		// orphaned <id>.jsonl.bak-<epoch> remains, restore it here so the
		// resume finds its history instead of starting empty.
		if i.Tool == "claude" {
			if restored, rErr := RestoreOrphanedConversationBackup(i, GetClaudeConfigDirForInstance(i)); rErr == nil && restored != "" {
				sessionLog.Info("resume: restored orphaned conversation backup id="+i.ClaudeSessionID+" reason=orphan_bak_restore_restart",
					slog.String("instance_id", i.ID),
					slog.String("claude_session_id", i.ClaudeSessionID),
					slog.String("path", restored),
					slog.String("reason", "orphan_bak_restore_restart"))
			}
		}
		prepInput := i.buildClaudeResumeCommand()
		resumeCmd, containerName, err := i.prepareCommand(prepInput)
		if err != nil {
			// #1924: a restart that fails here left StatusError with no reason.
			i.recordPrepareFailure(prepInput, err)
			return i.spawnPromptError(err)
		}
		if containerName != "" {
			i.SandboxContainer = containerName
		}
		ownershipCommand = resumeCmd
		mcpLog.Debug("respawn_pane_claude", slog.String("command", i.spawnCommandLogValue(resumeCmd)))

		// #1822 F2: assert AGENTDECK_PROFILE / CLAUDE_CONFIG_DIR host-side
		// BEFORE respawn-pane, not after. tmux applies the session environment
		// to a process at the moment it starts it, so setting it after
		// RespawnPane only takes effect for the *next* spawn — the process
		// RespawnPane is about to start still inherits whatever was set
		// previously. This branch also returns before the fallback recreate
		// path that would otherwise (re)assert it.
		i.ensureProfileEnv()
		i.ensureClaudeConfigDirEnv()

		// Use respawn-pane for atomic restart
		// This is more reliable than Ctrl+C + wait for shell + send command
		// respawn-pane -k kills the current process and starts the new command atomically
		i.armTmuxDiagnosticRedaction()
		i.dropInheritedEnv()
		if err := i.respawnRuntimePane(transition, resumeCmd); err != nil {
			mcpLog.Debug("respawn_pane_claude_failed", slog.String("error", i.spawnPromptErrorText(err)))
			return fmt.Errorf("failed to restart Claude session: %w", i.spawnPromptError(err))
		}
		i.commitLaunchToken() // the pane is this launch's now (#3603)

		mcpLog.Debug("respawn_pane_claude_succeeded")

		// Persist .sid sidecar so hook events after restart can be correlated
		WriteHookSessionAnchor(i.ID, i.ClaudeSessionID)

		// Re-capture MCPs after restart (they may have changed since session started)
		i.CaptureLoadedMCPs()

		// Start as WAITING - will go GREEN on next tick if Claude shows busy indicator
		i.Status = StatusWaiting
		return nil
	}

	// For Gemini: ALWAYS update session to get the most recent one
	// Krudony fix: don't skip when we already have an ID - the user may have started a NEW session
	if i.Tool == "gemini" {
		i.updateGeminiSessionForTransition()
	}

	// If Gemini session with known ID AND tmux session exists, use respawn-pane.
	if i.Tool == "gemini" && i.GeminiSessionID != "" && i.tmuxSession != nil && i.tmuxSession.Exists() {
		prepInput := i.buildGeminiCommand("gemini")
		resumeCmd, containerName, err := i.prepareCommand(prepInput)
		if err != nil {
			// #1924: a restart that fails here left StatusError with no reason.
			i.recordPrepareFailure(prepInput, err)
			return i.spawnPromptError(err)
		}
		if containerName != "" {
			i.SandboxContainer = containerName
		}
		ownershipCommand = resumeCmd
		sessionLog.Info("restart_gemini_respawn", slog.String("command", i.spawnCommandLogValue(resumeCmd)))

		// #1822 F2: gemini's rebuilt resume command carries no inline
		// AGENTDECK_PROFILE prefix, and this branch returns before the
		// fallback recreate path that would otherwise set it. Must run
		// BEFORE RespawnPane — tmux applies session env when it starts the
		// process, so asserting it after RespawnPane only affects the next
		// spawn, not the one just started.
		i.ensureProfileEnv()
		i.ensureClaudeConfigDirEnv()

		i.armTmuxDiagnosticRedaction()
		i.dropInheritedEnv()
		if err := i.respawnRuntimePane(transition, resumeCmd); err != nil {
			sessionLog.Info("restart_gemini_respawn_failed", slog.String("error", i.spawnPromptErrorText(err)))
			return fmt.Errorf("failed to restart Gemini session: %w", i.spawnPromptError(err))
		}
		i.commitLaunchToken() // the pane is this launch's now (#3603)

		sessionLog.Info("restart_gemini_respawn_succeeded")

		// Persist .sid sidecar so hook events after restart can be correlated
		WriteHookSessionAnchor(i.ID, i.GeminiSessionID)

		i.Status = StatusWaiting
		return nil
	}

	// If OpenCode session AND tmux session exists, use respawn-pane
	if i.Tool == "opencode" && i.tmuxSession != nil && i.tmuxSession.Exists() {
		// Refresh from OpenCode state while physical transition authority is
		// already held. The final assignment is committed by the transition's
		// binding plan; recursively entering the observation publisher here
		// would attempt to reacquire the spawn lock.
		if candidate := i.queryOpenCodeSession(); candidate != "" {
			i.OpenCodeSessionID = candidate
			i.OpenCodeDetectedAt = time.Now()
			i.OpenCodeStartedAt = 0
		}

		// Try to get session ID from tmux environment if not already set
		// (async detection stores it there but Instance might not have been saved)
		if i.OpenCodeSessionID == "" {
			if envID, err := i.tmuxSession.GetEnvironment("OPENCODE_SESSION_ID"); err == nil && envID != "" {
				i.OpenCodeSessionID = envID
				i.OpenCodeDetectedAt = time.Now()
				sessionLog.Info("restart_opencode_recovered_id", slog.String("session_id", envID))
			}
		}

		if i.OpenCodeSessionID == "" {
			i.OpenCodeStartedAt = time.Now().UnixMilli()
		}
		// Reuse the canonical builder so live-pane respawns retain the same
		// configured command, model, agent, and SSE flags as every other start.
		rawCmd := i.buildOpenCodeCommand("opencode")
		prepInput := rawCmd
		resumeCmd, containerName, err := i.prepareCommand(prepInput)
		if err != nil {
			// #1924: a restart that fails here left StatusError with no reason.
			i.recordPrepareFailure(prepInput, err)
			return i.spawnPromptError(err)
		}
		if containerName != "" {
			i.SandboxContainer = containerName
		}
		ownershipCommand = resumeCmd
		sessionLog.Info("restart_opencode_respawn", slog.String("command", i.spawnCommandLogValue(resumeCmd)))

		// #1822 F2: opencode's rebuilt resume command carries no inline
		// AGENTDECK_PROFILE prefix, and this branch returns before the
		// fallback recreate path that would otherwise set it. Must run
		// BEFORE RespawnPane — see the Claude branch above for why.
		i.ensureProfileEnv()
		i.ensureClaudeConfigDirEnv()

		i.armTmuxDiagnosticRedaction()
		i.dropInheritedEnv()
		if err := i.respawnRuntimePane(transition, resumeCmd); err != nil {
			sessionLog.Info("restart_opencode_respawn_failed", slog.String("error", i.spawnPromptErrorText(err)))
			return fmt.Errorf("failed to restart OpenCode session: %w", i.spawnPromptError(err))
		}
		i.commitLaunchToken() // the pane is this launch's now (#3603)

		// If no session ID, start async detection
		if i.OpenCodeSessionID == "" {
			go i.detectOpenCodeSessionAsync()
		}

		sessionLog.Info("restart_opencode_respawn_succeeded")

		// Persist .sid sidecar so hook events after restart can be correlated
		if i.OpenCodeSessionID != "" {
			WriteHookSessionAnchor(i.ID, i.OpenCodeSessionID)
		}

		i.Status = StatusWaiting
		return nil
	}

	// For Codex: try to update session ID, but only if we don't already have one.
	// When we already have a known session ID (from the database), trust it —
	// the disk scan can return a wrong ID when multiple instances share the same
	// project_path. The process probe is authoritative but only works when the
	// process is running, which it isn't during a restart.
	if IsCodexCompatible(i.Tool) && i.CodexSessionID == "" {
		i.mu.Lock()
		i.pendingCodexRestartWarning = ""
		i.mu.Unlock()
		candidate := i.adoptCodexSessionForRestart()
		if missingDep := candidate.missingDependency; missingDep != "" {
			i.mu.Lock()
			i.pendingCodexRestartWarning = codexProbeMissingWarning(missingDep)
			i.mu.Unlock()
			sessionLog.Warn("codex_probe_dep_missing_for_restart", slog.String("dependency", missingDep))
		}
	}

	// If Codex session AND tmux session exists, use respawn-pane
	if IsCodexCompatible(i.Tool) && i.tmuxSession != nil && i.tmuxSession.Exists() {
		// Try to get session ID from tmux environment if not already set.
		// Written under i.mu, as adoptCodexSessionForRestart does.
		if i.CodexSessionID == "" {
			if envID, err := i.tmuxSession.GetEnvironment("CODEX_SESSION_ID"); err == nil && envID != "" {
				i.mu.Lock()
				i.CodexSessionID = envID
				i.CodexDetectedAt = time.Now()
				i.mu.Unlock()
				sessionLog.Info("restart_codex_recovered_id", slog.String("session_id", envID))
			}
		}

		if i.CodexSessionID == "" {
			i.CodexStartedAt = time.Now().UnixMilli()
		}
		prepInput := i.buildCodexCommand(i.Command)
		resumeCmd, containerName, err := i.prepareCommand(prepInput)
		if err != nil {
			// #1924: a restart that fails here left StatusError with no reason.
			i.recordPrepareFailure(prepInput, err)
			return i.spawnPromptError(err)
		}
		if containerName != "" {
			i.SandboxContainer = containerName
		}
		ownershipCommand = resumeCmd
		sessionLog.Info("restart_codex_respawn", slog.String("command", i.spawnCommandLogValue(resumeCmd)))

		// #1822 F2: belt-and-suspenders to the inline prefix buildCodexCommand
		// already injects; this branch returns before the fallback recreate
		// path that would otherwise set it. Must run BEFORE RespawnPane —
		// see the Claude branch above for why.
		i.ensureProfileEnv()
		i.ensureClaudeConfigDirEnv()

		i.armTmuxDiagnosticRedaction()
		i.dropInheritedEnv()
		if err := i.respawnRuntimePane(transition, resumeCmd); err != nil {
			sessionLog.Info("restart_codex_respawn_failed", slog.String("error", i.spawnPromptErrorText(err)))
			return fmt.Errorf("failed to restart Codex session: %w", i.spawnPromptError(err))
		}
		i.commitLaunchToken() // the pane is this launch's now (#3603)

		// If no session ID, start async detection
		if i.CodexSessionID == "" {
			i.startCodexDetection()
		}

		sessionLog.Info("restart_codex_respawn_succeeded")

		// Persist .sid sidecar so hook events after restart can be correlated
		WriteHookSessionAnchor(i.ID, i.CodexSessionID)

		i.Status = StatusWaiting
		return nil
	}

	// If Cursor session AND tmux session exists, use respawn-pane.
	if i.Tool == "cursor" && i.tmuxSession != nil && i.tmuxSession.Exists() {
		prepInput := i.buildCursorCommand(i.Command, true)
		resumeCmd, containerName, err := i.prepareCommand(prepInput)
		if err != nil {
			// #1924: a restart that fails here left StatusError with no reason.
			i.recordPrepareFailure(prepInput, err)
			return i.spawnPromptError(err)
		}
		if containerName != "" {
			i.SandboxContainer = containerName
		}
		ownershipCommand = resumeCmd
		sessionLog.Info("restart_cursor_respawn", slog.String("command", i.spawnCommandLogValue(resumeCmd)))

		// #1822 F2: must run BEFORE RespawnPane — see the Claude branch above
		// for why (tmux applies session env at process start, not after).
		i.ensureProfileEnv()
		i.ensureClaudeConfigDirEnv()

		i.armTmuxDiagnosticRedaction()
		i.dropInheritedEnv()
		if err := i.respawnRuntimePane(transition, resumeCmd); err != nil {
			sessionLog.Info("restart_cursor_respawn_failed", slog.String("error", i.spawnPromptErrorText(err)))
			return fmt.Errorf("failed to restart Cursor session: %w", i.spawnPromptError(err))
		}
		i.commitLaunchToken() // the pane is this launch's now (#3603)

		sessionLog.Info("restart_cursor_respawn_succeeded")
		i.CaptureLoadedMCPs()
		i.Status = StatusWaiting
		return nil
	}

	// If custom tool with session resume support AND tmux session exists, use respawn-pane.
	// Resolve id and ToolDef once (avoid double GetGenericSessionID / env races
	// that could produce an empty --resume '' argv). Concurrent config reload
	// can drop the custom entry — never deref nil.
	if i.tmuxSession != nil && i.tmuxSession.Exists() {
		toolDef := GetToolDef(i.Tool)
		sessionID := i.GetGenericSessionID()
		if toolDef != nil && toolDef.ResumeFlag != "" && sessionID != "" {
			// The session ID env var is propagated via host-side SetEnvironment after tmux start.
			// Same shape as buildGenericCommand (shared helper) so start/restart cannot drift.
			rawCmd := i.buildGenericRespawnCommand(toolDef, sessionID)
			resumeCmd, containerName, err := i.prepareCommand(rawCmd)
			if err != nil {
				// #1924: a restart that fails here left StatusError with no reason.
				i.recordPrepareFailure(rawCmd, err)
				return i.spawnPromptError(err)
			}
			if containerName != "" {
				i.SandboxContainer = containerName
			}
			ownershipCommand = resumeCmd

			// The resume command embeds the conversation id, so it is not
			// logged; the fingerprint identifies the binding without
			// disclosing it (see fingerprintSessionID).
			sessionLog.Info("restart_generic_respawn",
				slog.String("tool", logging.SanitizeValue(i.Tool)),
				slog.String("session_id_fingerprint", fingerprintSessionID(sessionID)))

			// #1822 F2: this branch returns before the fallback recreate path,
			// so set the profile on the tmux session here too (the respawn line
			// itself exports AGENTDECK_PROFILE since #3451). Must run BEFORE
			// RespawnPane — see the Claude branch above for why.
			i.ensureProfileEnv()
			i.ensureClaudeConfigDirEnv()

			i.armTmuxDiagnosticRedaction()
			i.dropInheritedEnv()
			if err := i.respawnRuntimePane(transition, resumeCmd); err != nil {
				sessionLog.Info(
					"restart_generic_respawn_failed",
					slog.String("tool", i.Tool),
					slog.String("error", i.spawnPromptErrorText(err)),
				)
				return fmt.Errorf("failed to restart %s session: %w", i.Tool, i.spawnPromptError(err))
			}
			i.commitLaunchToken() // the pane is this launch's now (#3603)

			sessionLog.Info("restart_generic_respawn_succeeded", slog.String("tool", i.Tool))

			i.loadCustomPatternsFromConfig(i.tmuxSession) // Reload custom patterns
			i.Status = StatusWaiting
			return nil
		}
		// toolDef vanished or id emptied between checks — fall through to recreate.
	}

fallbackRecreate:
	mcpLog.Debug("restart_fallback_recreate")

	// (the watcher was already superseded at the top of restart(), which covers
	// this path and every early-returning respawn fast path alike.)

	// Kill only the predecessor captured under transition authority.
	prevTmux := i.tmuxSession
	prevKilled := transition.predecessorTerminated
	if transition.expected.TmuxSession != "" && !transition.predecessorTerminated {
		// Capture any in-pane Antigravity conversation switch (/clear, /resume)
		// from the live agy process before killing the pane, unless the caller
		// intentionally cleared the binding for a fresh restart.
		if i.Tool == "antigravity" {
			i.mu.RLock()
			cleared := i.antigravitySessionCleared
			i.mu.RUnlock()
			if !cleared {
				i.SyncAntigravitySessionID()
			}
		}
		mcpLog.Debug("restart_killing_old_session", slog.String("session_name", transition.expected.TmuxSession))
		if killErr := i.terminateTransitionPredecessor(transition); killErr != nil {
			return fmt.Errorf("failed to kill predecessor runtime: %w", killErr)
		} else {
			prevKilled = true
		}
	}

	// Fallback: recreate tmux session (for dead sessions or unknown ID)
	if transition.fresh {
		// A cold load must not rebind the predecessor's conversation from
		// its last hook. Clear it after teardown, before the new pane writes.
		i.ClearHookStatus()
	}
	i.recreateTmuxSession()

	// Prepare scratch CLAUDE_CONFIG_DIR for non-conductor claude workers
	// on the restart path too (issue #59, v1.7.68).
	i.prepareWorkerScratchConfigDirForSpawn() // also runs plugin auto-install per fix C1

	var command string
	if IsClaudeCompatible(i.Tool) && i.ClaudeSessionID != "" {
		command = i.buildClaudeResumeCommand()
	} else if i.Tool == "gemini" && i.GeminiSessionID != "" {
		command = i.buildGeminiCommand("gemini")
	} else if i.Tool == "opencode" && i.OpenCodeSessionID != "" {
		command = i.buildOpenCodeCommand("opencode")
	} else if IsCodexCompatible(i.Tool) && i.CodexSessionID != "" {
		command = i.buildCodexCommand(i.Command)
	} else if i.Tool == "hermes" {
		// Issue #2582: resume only the id this entry's own hooks recorded.
		if !transition.fresh {
			i.prepareHermesResume()
		}
		// Drop any stale hook state from the previous process, then seed a
		// synthetic "waiting" baseline. Hermes fires on_session_start only at
		// the FIRST TURN of a brand-new session (not at process launch), so
		// after a restart NOTHING writes a hook status until the user types:
		// without the clear a pre-restart on_session_finalize "dead" shows an
		// error ✕ for the whole freshness window, and without the seed the
		// session shows no state at all. The freshly respawned process sits at
		// its prompt, which is exactly "waiting".
		if _, err := i.seedHermesHookGeneration("waiting", false); err != nil {
			i.restoreTmuxBindingOnFailure(prevTmux, prevKilled)
			return fmt.Errorf("seed hermes restart baseline: %w", err)
		}
		command = i.buildHermesCommand(i.Command)
	} else if i.Tool == "kimi" {
		i.prepareKimiResume()
		if _, err := i.seedHermesHookGeneration("waiting", false); err != nil {
			i.restoreTmuxBindingOnFailure(prevTmux, prevKilled)
			return fmt.Errorf("seed kimi restart baseline: %w", err)
		}
		command = i.buildKimiCommand(i.Command)
	} else if i.Tool == "deepseek" {
		// Re-discover the workspace's newest dsh session on every resumptive restart, for
		// the same self-healing reason as hermes: a pruned session yields the
		// current newest, or "" — in which case the launch boots fresh instead
		// of resuming a dead ID forever. A no-op when [deepseek].resume_flag is
		// unset (the default), where restart is a plain re-boot and dsh's own
		// persistence under $DSH_HOME keeps the conversation reachable.
		// A headless restart replays the recorded task; every other profile
		// re-boots as before. deepSeekRestartCommand refuses rather than
		// rebuilding a taskless one-shot invocation.
		command = validatedDeepSeekRestartCommand
	} else if i.Tool == "muse" {
		// Re-discover the workspace's newest muse session on EVERY restart,
		// for the same self-healing reason as hermes/deepseek: a pruned
		// session yields the current newest, or "" — in which case the
		// launch boots fresh instead of resuming a dead ID forever. Bounded
		// by the last start so a restart cannot rebind to an older
		// unrelated conversation.
		if sid := i.discoverMuseResumeID(); sid != "" {
			command = i.buildMuseResumeCommand(sid)
		} else {
			command = i.buildMuseCommand(i.Command)
		}
	} else if i.Tool == "devin" {
		// Resume the recorded devin session; with none recorded, re-discover
		// the workspace's newest session bound since the last start, for the
		// same self-healing reason as muse/deepseek: a pruned session yields
		// the current newest, or "" — in which case the launch boots fresh
		// instead of resuming a dead ID forever.
		if sid := i.devinResumeTarget(); sid != "" {
			command = i.buildDevinResumeCommand(sid)
		} else {
			i.beginDevinSpawn()
			command = i.buildDevinCommand(i.Command)
		}
	} else {
		// Route to appropriate command builder based on tool
		switch {
		case IsClaudeCompatible(i.Tool):
			command = i.buildClaudeLaunchCommand(i.Command, "", transition.fresh)
		case i.Tool == "gemini":
			command = i.buildGeminiCommand(i.Command)
		case i.Tool == "antigravity":
			command = i.buildAntigravityLaunchCommand(i.buildAntigravityResumeCommand())
			i.AntigravityStartedAt = time.Now().UnixMilli()
		case i.Tool == "opencode":
			command = i.buildOpenCodeCommand(i.Command)
			// Record start time for async session ID detection
			i.OpenCodeStartedAt = time.Now().UnixMilli()
		case IsCodexCompatible(i.Tool):
			command = i.buildCodexCommand(i.Command)
			// Record start time for async session ID detection
			i.CodexStartedAt = time.Now().UnixMilli()
		case i.Tool == "pi":
			command = i.buildPiCommand(i.Command)
		case i.Tool == "omp":
			command = i.buildOMPCommand(i.Command)
		case i.Tool == "copilot":
			command = i.buildCopilotCommand(i.Command)
		case i.Tool == "crush":
			command = i.buildCrushCommand(i.Command)
		case i.Tool == "cursor":
			command = i.buildCursorCommand(i.Command, !transition.fresh)
		default:
			// Check if this is a custom tool with session resume config
			if toolDef := GetToolDef(i.Tool); toolDef != nil {
				command = i.buildGenericCommand(i.Command)
			} else {
				command = i.buildRestartEnvPrefix() + i.Command
				if i.Command == "" && command != "" {
					shell := ""
					if !i.IsSandboxed() && i.SSHHost == "" {
						shell = os.Getenv("SHELL")
					}
					if shell == "" {
						shell = "/bin/sh"
					}
					command += "exec " + shellescape.Quote(shell)
				}
			}
		}
	}
	command, containerName, err := i.prepareCommand(command)
	if err != nil {
		i.recordPrepareFailure(command, err) // #1924, sister path
		i.restoreTmuxBindingOnFailure(prevTmux, prevKilled)
		return i.spawnPromptError(err)
	}
	// Diagnostics keep no part of the command when the session carries a
	// prompt (see Start).
	diagnosticCommand := i.spawnDiagnosticCommand(command)
	ownershipCommand = diagnosticCommand
	if containerName != "" {
		i.SandboxContainer = containerName
	}

	// Load custom patterns for status detection (for custom tools).
	i.loadCustomPatternsFromConfig(i.tmuxSession)

	// Build tmux option overrides from config (e.g. allow-passthrough = "all").
	// Sandbox sessions also get remain-on-exit for dead-pane detection.
	i.tmuxSession.OptionOverrides = i.buildTmuxOptionOverrides()
	i.tmuxSession.RunCommandAsInitialProcess = i.IsSandboxed() || i.Tool != "shell" || i.tracksCommandExit()
	i.applyLaunchSettingsFromConfig()

	// Re-assert the declarative skill+mcp loadout before respawn — sister
	// call to Start(); config edits land on the next restart this way.
	ApplyConfiguredLoadout(i)

	mcpLog.Debug("restart_starting_new_session", slog.String("command", i.spawnCommandLogValue(command)))
	command, err = i.wrapTrackedCommandExit(command)
	if err != nil {
		i.restoreTmuxBindingOnFailure(prevTmux, prevKilled)
		return err
	}

	i.retireFastDeathWatchers() // #2805
	i.setInteractiveShellLaunchEnv()
	if transition.fresh {
		// #2954: a fresh restart starts a new conversation, whose boot is a
		// fresh start's (upstream's RestartFresh spawns it through Start).
		// Note the token before the spawn, as Start does.
		noteFreshStart(i, time.Now())
	}
	i.armTmuxDiagnosticRedaction()
	i.dropInheritedEnv()
	if err := i.tmuxSession.Start(command); err != nil {
		if transition.fresh {
			clearFreshStartToken(i.ID)
		}
		mcpLog.Debug("restart_start_failed", slog.String("error", i.spawnPromptErrorText(err)))
		// #1924: Start() and its sister path have recorded this since #1580,
		// but restart() never did — so the one case where the user has just
		// changed something and is most likely to ask "why?" was the one that
		// set StatusError with nothing to show for it.
		i.recordTmuxStartFailure(diagnosticCommand, err)
		i.restoreTmuxBindingOnFailure(prevTmux, prevKilled)
		i.Status = StatusError
		return fmt.Errorf("failed to restart tmux session: %w", i.spawnPromptError(err))
	}
	i.commitLaunchToken() // the pane is this launch's now (#3603)

	mcpLog.Debug("restart_start_succeeded")

	// CFG-07: emit the config-resolution log on restart too — triage must not
	// go dark on the exact scenario most likely to need debugging.
	if IsClaudeCompatible(i.Tool) {
		i.logClaudeConfigResolution()
	}

	// Set AGENTDECK_INSTANCE_ID for Claude hooks to identify this session
	// This enables real-time status updates via Stop/SessionStart hooks
	if err := i.tmuxSession.SetEnvironment("AGENTDECK_INSTANCE_ID", i.ID); err != nil {
		sessionLog.Warn("set_instance_id_failed", slog.String("error", err.Error()))
	}

	// Set AGENTDECK_PROFILE (host-side, tool-agnostic) so a bare `agent-deck`
	// command run inside this session resolves the session's own profile rather
	// than falling back to "default". Covers shells/OpenCode/etc. that have no
	// inline env-prefix injection of their own.
	i.ensureProfileEnv()
	i.ensureInteractiveShellEnv()
	i.ensureClaudeConfigDirEnv()

	// Propagate all known tool session IDs to the tmux environment (host-side).
	// This covers Restart() which uses buildClaudeResumeCommand() and similar
	// builders that no longer embed "tmux set-environment" in the shell string.
	i.SyncSessionIDsToTmux()

	// Re-capture MCPs after restart
	i.CaptureLoadedMCPs()

	// Start async session ID detection for OpenCode (if no ID yet)
	if i.Tool == "opencode" && i.OpenCodeSessionID == "" {
		go i.detectOpenCodeSessionAsync()
	}

	// Start async session ID detection for Codex (if no ID yet)
	if IsCodexCompatible(i.Tool) && i.CodexSessionID == "" {
		i.startCodexDetection()
	}

	// Start as WAITING - will go GREEN on next tick if Claude shows busy indicator
	if command != "" {
		i.Status = StatusWaiting
	} else {
		i.Status = StatusIdle
	}

	return nil
}

// restartFreshBindingCleared runs right after RestartFresh cleared the
// session binding, before the old process is killed. Tests replace it.
var restartFreshBindingCleared = func(*Instance) {}

const StoppedRestartFlagError = "--if-stopped cannot be combined with --all or --if-idle; --fresh requires --if-stopped and cannot be combined with --env"

// CheckStoppedRestart checks the current pane on the session's host before
// acting on a potentially stale stopped row from a remote dashboard.
func (i *Instance) CheckStoppedRestart(fresh bool) error {
	if i.GetStatusThreadSafe() == StatusQueued {
		return fmt.Errorf("session %q is queued", i.Title)
	}
	if ts := i.GetTmuxSession(); ts != nil {
		exists, err := ts.ProbeExists()
		if err != nil {
			return fmt.Errorf("checking whether session %q is stopped: %w", i.Title, err)
		}
		if exists && !ts.AllPanesDead() {
			return fmt.Errorf("session %q is already running", i.Title)
		}
	}
	if fresh && !i.CanRestartFresh() {
		return fmt.Errorf("session %q has no saved %s conversation to drop", i.Title, i.Tool)
	}
	return nil
}

// RestartFresh restarts the current tool without resuming the existing tool session.
// Binding release/selection is prepared only after transition authority and is
// committed atomically with the replacement runtime generation.
func (i *Instance) RestartFresh() error {
	return i.restartFresh(nil)
}

func (i *Instance) restartFresh(result *statedb.RuntimeState) error {
	if err := i.checkRecoveredTmuxOwnership(); err != nil {
		return fmt.Errorf("refusing to restart %q: %w", i.Title, err)
	}
	if _, err := i.restart(nil, true, result); err != nil {
		if !IsRestartPartialSuccess(err) {
			i.Status = StatusError
		}
		return fmt.Errorf("failed to restart session fresh: %w", err)
	}
	return nil
}

// SetGeminiModel sets the Gemini model for this session and triggers a restart if running.
func (i *Instance) SetGeminiModel(model string) error {
	i.GeminiModel = model
	sessionLog.Debug(
		"gemini_model_set",
		slog.String("model", model),
		slog.String("session_id", i.ID),
		slog.String("title", i.Title),
	)

	// Restart if the session is running so it picks up the new model
	if i.Exists() {
		return i.Restart()
	}
	return nil
}

// SupportsLaunchModel reports whether a newly-created session can receive an
// explicit model override through Agent Deck's generic session creation path.
func SupportsLaunchModel(tool string) bool {
	tool = CanonicalToolName(tool)
	return IsClaudeCompatible(tool) || tool == "gemini" || tool == "opencode" || tool == "omp" || tool == "kimi" || tool == "antigravity" || IsCodexCompatible(tool)
}

// ApplyLaunchModel stores a per-session model override in the tool-specific
// field that the relevant command builder already reads on start/restart.
func (i *Instance) ApplyLaunchModel(model string) error {
	model = strings.TrimSpace(model)
	if i == nil || model == "" {
		return nil
	}

	switch {
	case IsClaudeCompatible(i.Tool):
		opts := i.GetClaudeOptions()
		if opts == nil {
			userConfig, _ := LoadUserConfig()
			opts = NewClaudeOptions(userConfig)
		}
		opts.Model = model
		return i.SetClaudeOptions(opts)
	case i.Tool == "gemini":
		i.GeminiModel = model
		return nil
	case i.Tool == "antigravity":
		return i.applyAntigravityModel(model)
	case i.Tool == "opencode":
		opts := i.GetOpenCodeOptions()
		if opts == nil {
			userConfig, _ := LoadUserConfig()
			opts = NewOpenCodeOptions(userConfig)
		}
		opts.Model = model
		return i.SetOpenCodeOptions(opts)
	case i.Tool == "omp":
		opts := i.GetOMPOptions()
		if opts == nil {
			userConfig, _ := LoadUserConfig()
			opts = NewOMPOptions(userConfig)
		}
		opts.Model = model
		return i.SetOMPOptions(opts)
	case i.Tool == "kimi":
		opts := i.GetKimiOptions()
		if opts == nil {
			userConfig, _ := LoadUserConfig()
			opts = NewKimiOptions(userConfig)
		}
		opts.Model = model
		return i.SetKimiOptions(opts)
	case IsCodexCompatible(i.Tool):
		opts := i.GetCodexOptions()
		if opts == nil {
			userConfig, _ := LoadUserConfig()
			opts = NewCodexOptions(userConfig)
		}
		opts.Model = model
		return i.SetCodexOptions(opts)
	default:
		return fmt.Errorf("model selection is not supported for tool %q", i.Tool)
	}
}

// ClearLaunchModel removes any per-session model override so the session falls
// back to the configured default ([claude].default_model, etc.) on the next
// start/restart (#1436). Mirrors ApplyLaunchModel across tools; a no-op when
// no override is set.
func (i *Instance) ClearLaunchModel() error {
	if i == nil {
		return nil
	}
	switch {
	case IsClaudeCompatible(i.Tool):
		opts := i.GetClaudeOptions()
		if opts == nil {
			return nil
		}
		opts.Model = ""
		return i.SetClaudeOptions(opts)
	case i.Tool == "gemini":
		i.GeminiModel = ""
		return nil
	case i.Tool == "antigravity":
		return i.clearAntigravityModel()
	case i.Tool == "opencode":
		opts := i.GetOpenCodeOptions()
		if opts == nil {
			return nil
		}
		opts.Model = ""
		return i.SetOpenCodeOptions(opts)
	case i.Tool == "omp":
		opts := i.GetOMPOptions()
		if opts == nil {
			return nil
		}
		opts.Model = ""
		return i.SetOMPOptions(opts)
	case i.Tool == "kimi":
		opts := i.GetKimiOptions()
		if opts == nil {
			return nil
		}
		opts.Model = ""
		return i.SetKimiOptions(opts)
	case IsCodexCompatible(i.Tool):
		opts := i.GetCodexOptions()
		if opts == nil {
			return nil
		}
		opts.Model = ""
		return i.SetCodexOptions(opts)
	default:
		return nil
	}
}

// CanRestart returns true if the session can be restarted
// For Claude sessions with known ID: can always restart (interrupt and resume)
// For Gemini sessions with known ID: can always restart (interrupt and resume)
// For OpenCode sessions with known ID: can always restart (interrupt and resume)
// For Codex sessions with known ID: can always restart (interrupt and resume)
// For custom tools with session resume config: can restart if session ID available
// For other sessions: only if dead/error state
func (i *Instance) CanRestart() bool {
	// The fields CanRestartWith reads, read here as before (unlocked).
	return i.CanRestartWith(DisplayFields{
		Tool: i.Tool, Command: i.Command, ProjectPath: i.ProjectPath, Status: i.Status,
		ClaudeSessionID: i.ClaudeSessionID, GeminiSessionID: i.GeminiSessionID,
		OpenCodeSessionID: i.OpenCodeSessionID, CodexSessionID: i.CodexSessionID,
	})
}

// CanRestartWith is CanRestart decided on f, a locked copy of the tool,
// session ids and status, for the TUI: a web edit writes the tool and the
// status sweep the status under mu from their own goroutines (#3639).
func (i *Instance) CanRestartWith(f DisplayFields) bool {
	// Gemini sessions with known session ID can always be restarted
	if f.Tool == "gemini" && f.GeminiSessionID != "" {
		return true
	}

	// Claude sessions with known session ID can always be restarted
	if IsClaudeCompatible(f.Tool) && f.ClaudeSessionID != "" {
		return true
	}

	// Claude sessions without ID can still restart (will start fresh or
	// resume the latest JSONL via ensureClaudeSessionIDFromDisk). REQ-7
	// reopen #911: custom-command Claude sessions (Tool=claude with a
	// wrapper Command) bypass happy-path session-id capture and have an
	// intentionally empty ClaudeSessionID. Without this branch they fall
	// to the dead-or-error fallback below and the registry refuses
	// restart even when the underlying tmux pane is alive — the false-
	// error class this issue tracks. Mirrors the opencode/codex policy.
	if IsClaudeCompatible(f.Tool) {
		return true
	}

	// OpenCode sessions with known session ID can always be restarted
	if f.Tool == "opencode" && f.OpenCodeSessionID != "" {
		return true
	}

	// OpenCode sessions without ID can still restart (will start fresh)
	// This allows restart even before session ID is detected
	if f.Tool == "opencode" {
		return true
	}

	// Codex sessions with known session ID can always be restarted
	if IsCodexCompatible(f.Tool) && f.CodexSessionID != "" {
		return true
	}

	// Codex sessions without ID can still restart (will start fresh)
	// This allows restart even before session ID is detected
	if IsCodexCompatible(f.Tool) {
		return true
	}

	// Pi sessions are scoped to an Agent Deck instance-specific session dir and
	// can always be relaunched with --continue.
	if f.Tool == "pi" {
		return true
	}

	// omp sessions are scoped to an Agent Deck instance-specific session dir
	// and can always be relaunched with --continue (verified live: --continue
	// on a fresh empty --session-dir starts a new session gracefully).
	if f.Tool == "omp" {
		return true
	}

	// Cursor sessions resume via --continue on restart (workspace-scoped chat).
	if f.Tool == "cursor" {
		return true
	}

	// Hermes resumes via `--resume <id>`, the id its own hooks recorded
	// (#2582). Always restartable (resumes when an id is recorded, else starts
	// fresh) rather than only when dead/errored,
	// which left a live hermes session silently un-restartable.
	if f.Tool == "hermes" {
		return true
	}
	if f.Tool == "kimi" {
		return true
	}

	// DeepSeek Harness is restartable: a restart re-boots the same profile in
	// the same workspace against the same $DSH_HOME, so every conversation dsh
	// persisted stays reachable whether or not the configured profile's app
	// accepts a resume flag. Gating this on "dead or errored" would leave a live
	// dsh session silently un-restartable, the exact hermes bug above.
	//
	// The headless profile is the exception, and it is a REAL one rather than a
	// conservative guess: a one-shot's task is its whole invocation, so without
	// a recorded task there is nothing to restart INTO — the rebuild would be
	// `dsh --profile headless`, which dsh rejects. Claiming restartability there
	// promises an action that can only fail (PR #1942 review, P1c).
	if f.Tool == "deepseek" {
		if i.deepSeekPromptDelivery() == DeepSeekPromptCommandLine {
			return strings.TrimSpace(i.DeepSeekTask) != ""
		}
		return true
	}

	// Antigravity restarts with its stored command, including any explicit
	// --conversation flag. Without one, it starts a fresh conversation.
	if f.Tool == "antigravity" {
		return true
	}

	// Devin resumes its recorded session with `--resume <id>` and starts
	// fresh when none is recorded, so a live Devin session can always restart.
	// Without this it fell through to CanRestartGeneric, which has no
	// definition for the built-in name, and a live session was refused.
	if f.Tool == "devin" {
		return true
	}

	// Custom tools: check if they have session resume support
	if i.CanRestartGenericWith(f) {
		return true
	}

	// Other sessions: only if dead or error
	return f.Status == StatusError || i.tmuxSession == nil || !i.tmuxSession.Exists()
}

// CanRestartFresh returns true when the session has a known tool session binding
// that can be intentionally discarded to start with a new session ID.
func (i *Instance) CanRestartFresh() bool {
	// The tool and session ids are read as one locked copy: SetField writes
	// them under mu from the web and CLI goroutines (#3639).
	return i.CanRestartFreshWith(i.DisplayFieldsThreadSafe())
}

// CanRestartFreshWith is CanRestartFresh decided on f, a locked copy of the
// session's fields, without reading them again: the TUI passes the copy it
// took without waiting (#1753, #3639). The generic-id rule may still ask tmux.
func (i *Instance) CanRestartFreshWith(f DisplayFields) bool {
	if can, decided := f.CanRestartFreshFromFields(); decided {
		return can
	}
	tool := f.Tool
	// Devin fresh-restart, like Antigravity's, is only meaningful when there
	// is a recorded conversation to discard.
	if tool == "devin" {
		return i.devinRecordedResumeIDWith(f) != ""
	}
	// Antigravity fresh-restart is only meaningful when a binding exists to
	// discard; otherwise every restart already starts a new conversation.
	if tool == "antigravity" {
		if bound := strings.TrimSpace(f.AntigravitySessionID); bound != "" {
			return true
		}
		return extractAntigravityConversationID(f.Command, f.Wrapper) != ""
	}
	// DeepSeek fresh-restart is only meaningful when there is a resume binding
	// to discard. With [deepseek].resume_flag unset (the default) every restart
	// is already fresh, so offering "restart fresh" as a distinct action would
	// promise a difference that does not exist.
	if tool == "deepseek" {
		return DeepSeekSupportsResume()
	}
	return i.CanRestartGenericWith(f)
}

// regenerateMCPConfig regenerates .mcp.json with current pool status
// If socket pool is running, MCPs will use socket configs (nc -U /tmp/...)
// Otherwise, MCPs will use stdio configs (npx ...)
// Returns error if .mcp.json write fails
func (i *Instance) regenerateMCPConfig() error {
	if IsCodexCompatible(i.Tool) {
		ClearCodexMCPCache(i.getCodexHomeDir())
		mcpInfo := i.GetMCPInfo()
		if mcpInfo == nil || len(mcpInfo.Global) == 0 {
			return nil
		}
		if err := i.WriteGlobalMCPConfig(mcpInfo.Global); err != nil {
			mcpLog.Debug("regen_codex_mcp_failed", slog.String("error", err.Error()))
			return fmt.Errorf("failed to regenerate Codex MCP config: %w", err)
		}
		mcpLog.Debug("regen_codex_mcp_succeeded", slog.String("title", i.Title), slog.Int("mcp_count", len(mcpInfo.Global)))
		return nil
	}

	if i.Tool == "cursor" {
		ClearCursorMCPCache(i.ProjectPath)
		mcpInfo := i.GetMCPInfo()
		if mcpInfo == nil || !mcpInfo.HasAny() {
			return nil
		}

		switch GetMCPDefaultScope() {
		case "global", "user":
			globalMCPs := mcpInfo.Global
			if len(globalMCPs) == 0 {
				return nil
			}
			if err := i.WriteGlobalMCPConfig(globalMCPs); err != nil {
				mcpLog.Debug("regen_cursor_global_mcp_failed", slog.String("error", err.Error()))
				return fmt.Errorf("failed to regenerate Cursor global MCP config: %w", err)
			}
			mcpLog.Debug("regen_cursor_global_mcp_succeeded", slog.String("title", i.Title), slog.Int("mcp_count", len(globalMCPs)))
		default:
			localMCPs := mcpInfo.Local()
			if len(localMCPs) == 0 {
				return nil
			}
			if err := i.WriteLocalMCPConfig(localMCPs); err != nil {
				mcpLog.Debug("regen_cursor_project_mcp_failed", slog.String("error", err.Error()))
				return fmt.Errorf("failed to regenerate .cursor/mcp.json: %w", err)
			}
			mcpLog.Debug("regen_cursor_project_mcp_succeeded", slog.String("title", i.Title), slog.Int("mcp_count", len(localMCPs)))
		}
		return nil
	}

	ClearMCPCache(i.ProjectPath) // Force fresh read from disk (not stale 30s cache)
	mcpInfo := GetMCPInfo(i.ProjectPath)
	if mcpInfo == nil {
		return nil // No MCP info, nothing to regenerate
	}

	switch GetMCPDefaultScope() {
	case "global":
		globalMCPs := mcpInfo.Global
		if len(globalMCPs) == 0 {
			return nil
		}
		if err := WriteGlobalMCP(globalMCPs); err != nil {
			mcpLog.Debug("regen_global_mcp_failed", slog.String("error", err.Error()))
			return fmt.Errorf("failed to regenerate global MCP config: %w", err)
		}
		mcpLog.Debug(
			"regen_global_mcp_succeeded",
			slog.String("title", i.Title),
			slog.Int("mcp_count", len(globalMCPs)),
		)
	case "user":
		userMCPs := GetUserMCPNames()
		if len(userMCPs) == 0 {
			return nil
		}
		if err := WriteUserMCP(userMCPs); err != nil {
			mcpLog.Debug("regen_user_mcp_failed", slog.String("error", err.Error()))
			return fmt.Errorf("failed to regenerate user MCP config: %w", err)
		}
		mcpLog.Debug("regen_user_mcp_succeeded", slog.String("title", i.Title), slog.Int("mcp_count", len(userMCPs)))
	default:
		localMCPs := mcpInfo.Local()
		if len(localMCPs) == 0 {
			return nil
		}
		// WriteMCPJsonFromConfig checks pool status and writes socket configs if pool is running
		if err := WriteMCPJsonFromConfig(i.ProjectPath, localMCPs); err != nil {
			mcpLog.Debug("regen_local_mcp_failed", slog.String("error", err.Error()))
			return fmt.Errorf("failed to regenerate .mcp.json: %w", err)
		}
		mcpLog.Debug("regen_local_mcp_succeeded", slog.String("title", i.Title), slog.Int("mcp_count", len(localMCPs)))
	}
	return nil
}
