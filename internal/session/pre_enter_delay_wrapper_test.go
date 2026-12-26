package session

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/asheshgoplani/agent-deck/internal/tmux"
	"github.com/stretchr/testify/require"
)

// A reload prepares a replacement before publishing it. The old wrapper
// must keep its own key while the replacement gets the new tool's key.
func TestNewTmuxWrapperLocked_SubmitKeyFollowsPreparedWrapper(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tmux"), []byte(`#!/bin/sh
for arg do
    case "$arg" in
        display-message) echo '%7'; exit 0 ;;
        send-keys) for key do :; done; echo "$key" >> "$KEY_LOG"; exit 0 ;;
    esac
done
exit 1
`), 0o700))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	log := filepath.Join(dir, "keys")
	t.Setenv("KEY_LOG", log)
	inst := &Instance{ID: "submit", Title: "submit", ProjectPath: dir, Tool: "antigravity"}
	inst.tmuxSession = tmux.ReconnectSessionLazy("old", inst.Title, dir, "shell", "idle")
	next := inst.newTmuxWrapperLocked("new", "")
	for _, sess := range []*tmux.Session{inst.tmuxSession, next} {
		pane, err := sess.PinPane()
		require.NoError(t, err)
		require.NoError(t, pane.SendEnterChecked(nil))
	}
	keys, err := os.ReadFile(log)
	require.NoError(t, err)
	require.Equal(t, "Enter\nM-m\n", string(keys))
}

// A wrapper prepared for a live runtime (storage load, runtime adoption,
// discovery) gets the tool's pre-Enter delay (#3064) from
// configureTmuxWrapperLocked before it is installed, so the instance may have
// no wrapper yet. Setting it on i.tmuxSession instead dereferenced a nil
// wrapper on adoption and, had that been guarded, left the adopted wrapper
// with the transport default.
func TestNewTmuxWrapperLocked_SetsPreEnterDelayOnThePreparedWrapper(t *testing.T) {
	want := preEnterDelayForTool("devin")
	if want == 0 {
		t.Fatal("precondition: devin has a pre-Enter delay")
	}
	inst := &Instance{ID: "pre-enter-devin", Title: "pre-enter", Tool: "devin", ProjectPath: t.TempDir()}
	sess := inst.newTmuxWrapperLocked("agentdeck_pre_enter_devin", "")
	if got := sess.PreEnterDelay(); got != want {
		t.Fatalf("prepared wrapper pre-Enter delay = %v, want %v", got, want)
	}
	if inst.tmuxSession != nil {
		t.Fatal("preparing a wrapper installed it on the instance")
	}
}
