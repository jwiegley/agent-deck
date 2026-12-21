package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/asheshgoplani/agent-deck/internal/session"
)

// Exercise both CLI entry points against a single persistent server as its
// population changes. TestMain supplies a private TMUX_TMPDIR. The lifecycle
// gate shadows tmux for other tests; only this fixture needs the real client.
func TestRuntimeLifecycle_RemoveOnPersistentServer(t *testing.T) {
	if path := os.Getenv("AGENTDECK_LIFECYCLE_REAL_PATH"); path != "" {
		t.Setenv("PATH", path)
	}
	socket := removeDeadPaneSocket(t, "persist")
	other := removeDeadPaneSocket(t, "other")
	tmuxOnSocket(t, socket, "-f", "/dev/null", "start-server", ";", "set-option", "-s", "exit-empty", "off")
	for _, phase := range []string{"empty", "sibling", "empty-again", "concurrent"} {
		t.Run(phase, func(t *testing.T) {
			tm := func(args ...string) string { return tmuxOnSocket(t, socket, args...) }
			home := t.TempDir()
			writeAddUserConfig(t, home, "[tmux]\nsocket_name = '"+socket+"'\n")
			id := issue2806WorktreeSession(t, home, "transcripts", session.StatusError)
			worktree := filepath.Join(home, "wt-transcripts")
			var rows []struct {
				Name   string `json:"tmux_session"`
				Socket string `json:"tmux_socket_name"`
			}
			if err := json.Unmarshal([]byte(readSessionsJSON(t, home)), &rows); err != nil || len(rows) != 1 || rows[0].Name == "" || rows[0].Socket != socket {
				t.Fatalf("unexpected fixture: %+v, %v", rows, err)
			}
			name := rows[0].Name
			tmuxOnSocket(t, other, "new-session", "-d", "-s", name, "sleep 120")
			defer tmuxOnSocket(t, other, "kill-session", "-t", "="+name)
			if got := tm("list-sessions", "-F", "#{session_id}"); got != "" {
				t.Fatalf("expected empty server, got %q", got)
			}
			args := []string{"session", "remove", id, "--prune-worktree"}
			switch phase {
			case "concurrent":
				// Interleave a real creation after has-session but before
				// the corroborating inventory. No row or worktree cleanup
				// is safe, even when the new session is unrelated.
				real, err := exec.LookPath("tmux")
				if err != nil {
					t.Fatal(err)
				}
				bin := t.TempDir()
				shim := `#!/bin/sh
case " $* " in
  *" list-sessions -F #{session_id} "*)
    "$REAL_TMUX" -L "$TEST_SOCKET" new-session -d -s concurrent 'sleep 120' || exit 3;;
esac
exec "$REAL_TMUX" "$@"
`
				if err := os.WriteFile(filepath.Join(bin, "tmux"), []byte(shim), 0o755); err != nil {
					t.Fatal(err)
				}
				env := []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "REAL_TMUX=" + real, "TEST_SOCKET=" + socket}
				out, stderr, code := runAgentDeckEnv(t, home, "", env, args...)
				if code != 1 || !strings.Contains(out+stderr, "cannot prove tmux session") || !removeGuardListed(t, home, id) {
					t.Fatalf("conflicting inventory not protected: %d %s %s", code, out, stderr)
				}
				if _, err := os.Stat(worktree); err != nil {
					t.Fatal(err)
				}
				tm("kill-session", "-t", "=concurrent")
			case "sibling":
				tm("new-session", "-d", "-s", name+"-other", "sleep 120")
				defer tm("kill-session", "-t", "="+name+"-other")
			case "empty-again":
				args = []string{"remove", id}
				// An unstamped replacement must block deletion, not inherit
				// the old row's authority. Retry after it goes away.
				tm("new-session", "-d", "-s", name, "sleep 120")
				if out, stderr, code := runAgentDeck(t, home, args...); code != 1 || !removeGuardListed(t, home, id) {
					t.Fatalf("live replacement not protected: %d %s %s", code, out, stderr)
				}
				if _, err := os.Stat(worktree); err != nil {
					t.Fatal(err)
				}
				tm("kill-session", "-t", "="+name)
			}
			if out, stderr, code := runAgentDeck(t, home, args...); code != 0 || removeGuardListed(t, home, id) {
				t.Fatalf("stale session not removed: %d %s %s", code, out, stderr)
			}
			if _, err := os.Stat(worktree); !os.IsNotExist(err) {
				t.Fatalf("worktree not pruned: %v", err)
			}
			tmuxOnSocket(t, other, "has-session", "-t", "="+name)
			if phase == "sibling" {
				tm("has-session", "-t", "="+name+"-other")
			}
		})
	}
}
