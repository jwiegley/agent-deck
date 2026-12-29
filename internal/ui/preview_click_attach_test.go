package ui

import (
	"strings"
	"testing"

	"github.com/asheshgoplani/agent-deck/internal/session"
	"github.com/asheshgoplani/agent-deck/internal/tmux"
	tea "github.com/charmbracelet/bubbletea"
)

func newPreviewClickTestHome(width, height int, embedded bool) (*Home, *session.Instance) {
	inst := session.NewInstanceWithTool("preview-target", "/tmp/preview-target", "claude")
	inst.SetTmuxSessionForTest(tmux.NewSession("preview-target", "/tmp/preview-target"))
	items := []session.Item{
		{Type: session.ItemTypeSession, Session: inst, Level: 0},
	}
	home := newTestHomeWithItems(width, height, items)
	home.embeddedLayout = embedded
	home.instances = []*session.Instance{inst}
	home.instanceByID = map[string]*session.Instance{inst.ID: inst}
	home.sessionExists = func(*session.Instance) bool { return true }
	home.insertOpenKeySender = func(insertTargetRef) (insertKeySender, error) {
		return &fakeInsertKeySender{}, nil
	}
	home.cursor = 0
	return home, inst
}

func assertPreviewClickIgnored(t *testing.T, home *Home, x, y int) {
	t.Helper()
	cursor := home.cursor
	model, cmd := home.Update(tea.MouseMsg{X: x, Y: y, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
	h := model.(*Home)
	if h.cursor != cursor || h.isAttaching.Load() || h.embeddedMode || cmd != nil || len(h.resumingSessions) != 0 {
		t.Fatalf("preview click: cursor=%d (was %d), attaching=%v embedded=%v cmd=%v resuming=%d",
			h.cursor, cursor, h.isAttaching.Load(), h.embeddedMode, cmd != nil, len(h.resumingSessions))
	}
}

func TestPreviewClickIgnoredOnSession(t *testing.T) {
	for _, tc := range []struct {
		name     string
		embedded bool
		exists   bool
	}{
		{"classic running", false, true},
		{"embedded running", true, true},
		{"classic stopped", false, false},
		{"embedded stopped", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dual, _ := newPreviewClickTestHome(100, 30, tc.embedded)
			dual.sessionExists = func(*session.Instance) bool { return tc.exists }
			assertPreviewClickIgnored(t, dual, 60, 10)

			stacked, _ := newPreviewClickTestHome(65, 40, tc.embedded)
			stacked.sessionExists = dual.sessionExists
			top := stacked.stackedPreviewTopY()
			if top < 0 {
				t.Fatal("expected stacked preview")
			}
			assertPreviewClickIgnored(t, stacked, 15, top+1)
		})
	}
}

func TestPreviewClickIgnoredOnRemoteSession(t *testing.T) {
	remote := &session.RemoteSessionInfo{ID: "remote-1", Title: "lab-claude", Status: "running", Tool: "claude"}
	items := []session.Item{
		{Type: session.ItemTypeRemoteSession, RemoteSession: remote, RemoteName: "lab", Level: 1},
	}
	home := newTestHomeWithItems(100, 30, items)
	home.embeddedLayout = true
	home.insertOpenKeySender = func(insertTargetRef) (insertKeySender, error) {
		return &fakeInsertKeySender{}, nil
	}
	home.cursor = 0

	assertPreviewClickIgnored(t, home, 60, 10)
}

func TestPreviewClickIgnoresNonLeftAndNonPress(t *testing.T) {
	cases := []struct {
		name string
		msg  tea.MouseMsg
	}{
		{"right click", tea.MouseMsg{X: 60, Y: 10, Button: tea.MouseButtonRight, Action: tea.MouseActionPress}},
		{"middle click", tea.MouseMsg{X: 60, Y: 10, Button: tea.MouseButtonMiddle, Action: tea.MouseActionPress}},
		{"left release", tea.MouseMsg{X: 60, Y: 10, Button: tea.MouseButtonLeft, Action: tea.MouseActionRelease}},
		{"left motion", tea.MouseMsg{X: 60, Y: 10, Button: tea.MouseButtonLeft, Action: tea.MouseActionMotion}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home, _ := newPreviewClickTestHome(100, 30, false)
			model, cmd := home.Update(tc.msg)
			h := model.(*Home)
			if h.isAttaching.Load() || h.embeddedMode || cmd != nil {
				t.Fatalf("%s inside preview pane should not attach (isAttaching=%v embeddedMode=%v cmd=%v)",
					tc.name, h.isAttaching.Load(), h.embeddedMode, cmd != nil)
			}
		})
	}
}

func TestPreviewClickIgnoresOutsidePreviewAreaAndNonAttachable(t *testing.T) {
	t.Run("header", func(t *testing.T) {
		home, _ := newPreviewClickTestHome(100, 30, false)
		model, cmd := home.Update(tea.MouseMsg{X: 60, Y: 0, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
		if model.(*Home).isAttaching.Load() || cmd != nil {
			t.Fatalf("click on header should not attach")
		}
	})

	t.Run("filter bar", func(t *testing.T) {
		home, _ := newPreviewClickTestHome(100, 30, false)
		model, cmd := home.Update(tea.MouseMsg{X: 60, Y: 1, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
		if model.(*Home).isAttaching.Load() || cmd != nil {
			t.Fatalf("click on filter bar should not attach")
		}
	})

	t.Run("footer help bar", func(t *testing.T) {
		home, _ := newPreviewClickTestHome(100, 30, false)
		model, cmd := home.Update(tea.MouseMsg{X: 60, Y: home.height - 1, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
		if model.(*Home).isAttaching.Load() || cmd != nil {
			t.Fatalf("click on footer should not attach")
		}
	})

	t.Run("divider starts drag instead of attach", func(t *testing.T) {
		home, _ := newPreviewClickTestHome(100, 30, false)
		dividerX := home.sessionsPaneWidth() + 1
		model, cmd := home.Update(tea.MouseMsg{X: dividerX, Y: 10, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
		h := model.(*Home)
		if h.isAttaching.Load() || cmd != nil {
			t.Fatalf("click on divider should not attach")
		}
		if !h.draggingDivider {
			t.Fatalf("click on divider should still start divider drag")
		}
	})

	t.Run("single column layout has no preview pane", func(t *testing.T) {
		home, _ := newPreviewClickTestHome(45, 30, false)
		model, _ := home.Update(tea.MouseMsg{X: 30, Y: 10, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
		if model.(*Home).isAttaching.Load() {
			t.Fatalf("click in single-column layout should not attach")
		}
	})

	t.Run("modal visible blocks attach", func(t *testing.T) {
		home, _ := newPreviewClickTestHome(100, 30, false)
		home.search.Show()
		model, cmd := home.Update(tea.MouseMsg{X: 60, Y: 10, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
		if model.(*Home).isAttaching.Load() || cmd != nil {
			t.Fatalf("click in preview pane while modal is visible should not attach")
		}
	})

	t.Run("selected group is not toggled or attached", func(t *testing.T) {
		home := NewHome()
		home.width = 100
		home.height = 30
		home.initialLoading = false
		home.groupTree = session.NewGroupTree([]*session.Instance{})
		home.groupTree.CreateGroup("grp")
		home.rebuildFlatItems()
		home.cursor = 0
		wasExpanded := home.flatItems[0].Group.Expanded

		model, cmd := home.Update(tea.MouseMsg{X: 60, Y: 10, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
		h := model.(*Home)
		if h.isAttaching.Load() || h.embeddedMode || cmd != nil {
			t.Fatalf("click in preview pane on group should not attach")
		}
		if h.flatItems[0].Group.Expanded != wasExpanded {
			t.Fatalf("click in preview pane should not toggle selected group")
		}
	})
}

func TestPreviewClickKeyboardPathUnchanged(t *testing.T) {
	home, inst := newPreviewClickTestHome(100, 30, true)

	// 'o' still opens the inline prompt input dialog without attaching.
	model, _ := home.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'o'}})
	h := model.(*Home)
	if !h.promptInputDialog.IsVisible() {
		t.Fatalf("'o' hotkey did not open promptInputDialog")
	}
	if h.embeddedMode || h.isAttaching.Load() {
		t.Fatalf("'o' hotkey unexpectedly attached")
	}

	// Esc closes prompt dialog, then Enter still attaches to the selected session.
	model, _ = h.Update(tea.KeyMsg{Type: tea.KeyEsc})
	h = model.(*Home)
	model, cmd := h.Update(tea.KeyMsg{Type: tea.KeyEnter})
	h = model.(*Home)
	if !h.embeddedMode || h.insertModeSessionID != inst.ID || cmd == nil {
		t.Fatalf("Enter hotkey did not enter embedded mode for %q (embedded=%v id=%q cmd=%v)",
			inst.ID, h.embeddedMode, h.insertModeSessionID, cmd != nil)
	}
}

func TestPreviewClickBlockedOnCostDashboard(t *testing.T) {
	for _, tc := range []struct {
		name     string
		embedded bool
		exists   bool
	}{
		{"classic running", false, true},
		{"embedded running", true, true},
		{"classic stopped", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, _ := newPreviewClickTestHome(100, 30, tc.embedded)
			home.sessionExists = func(*session.Instance) bool { return tc.exists }
			home.showCostDashboard = true

			model, cmd := home.Update(tea.MouseMsg{X: 60, Y: 10, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
			h := model.(*Home)
			if h.isAttaching.Load() || h.embeddedMode || cmd != nil || len(h.resumingSessions) > 0 {
				t.Fatalf("click on cost dashboard should not attach or restart (isAttaching=%v embeddedMode=%v cmd=%v resuming=%d)",
					h.isAttaching.Load(), h.embeddedMode, cmd != nil, len(h.resumingSessions))
			}
		})
	}
}

func TestPreviewClickBlockedDuringSessionRefPick(t *testing.T) {
	for _, embedded := range []bool{false, true} {
		name := "classic"
		if embedded {
			name = "embedded"
		}
		t.Run(name, func(t *testing.T) {
			home, inst := newPreviewClickTestHome(100, 30, embedded)
			home.sessionRef.srcID = inst.ID
			home.sessionRef.srcTitle = inst.Title

			model, cmd := home.Update(tea.MouseMsg{X: 60, Y: 10, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
			h := model.(*Home)
			if h.isAttaching.Load() || h.embeddedMode || cmd != nil {
				t.Fatalf("preview click during session-ref pick should not attach (isAttaching=%v embeddedMode=%v cmd=%v)",
					h.isAttaching.Load(), h.embeddedMode, cmd != nil)
			}
			if !h.sessionRefPicking() {
				t.Fatalf("session-ref pick should remain active after ignored preview click")
			}
		})
	}
}

func TestPreviewClickIgnoredBeforeAndAfterSizeWarningClears(t *testing.T) {
	h, _ := newPreviewClickTestHome(100, 10, false)
	click := tea.MouseMsg{X: 60, Y: 4, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress}
	if !strings.Contains(h.View(), "Terminal too small") {
		t.Fatal("expected a size warning instead of the preview")
	}
	if _, cmd := h.Update(click); h.isAttaching.Load() || cmd != nil {
		t.Fatalf("click on size warning attached=%t command=%t", h.isAttaching.Load(), cmd != nil)
	}
	h.height = 30
	assertPreviewClickIgnored(t, h, click.X, click.Y)
}
