package tmux

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Exercise the destructive probe, including its initial ENOENT exception.
// A socket that vanishes during corroboration is NOT an initial ENOENT.
func TestRuntimeLifecycle_PersistentServerProof(t *testing.T) {
	for _, tc := range []struct {
		name, inventory string
		absent          bool
	}{
		{"empty", `echo "$SOCKET"`, true},
		{"session appeared", `echo '$9'; echo "$SOCKET"`, false},
		{"wrong socket", `echo "$SOCKET.other"`, false},
		{"socket replaced", `mv "$SOCKET.other" "$SOCKET"; echo "$SOCKET"`, false},
		{"socket vanished", `echo "error connecting to $SOCKET (No such file or directory)" >&2; exit 1`, false},
		{"inventory refused", `echo 'permission denied' >&2; exit 1`, false},
		{"protocol", `echo 'protocol version mismatch' >&2; exit 1`, false},
		{"silent client", `exit 0`, false},
		{"warning", `echo warning >&2; echo "$SOCKET"`, false},
		{"timeout", `exec sleep 10`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			socket, path := serverlessSocket(t, true)
			leaveStaleSocketFile(t, path+".other")
			bin := t.TempDir()
			script := `#!/bin/sh
[ "$1" != -u ] || shift
[ "$1" = -L ] && [ "$2" = nsp ] || exit 21
shift 2
case "$1" in
has-session) [ "$2" = -t ] && [ "$3" = '=stale' ] || exit 22
    echo 'no current target' >&2; exit 1;;
list-sessions) echo called >> "$SOCKET.calls"; ` + tc.inventory + `;;
*) exit 23;;
esac
`
			if err := os.WriteFile(filepath.Join(bin, "tmux"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
			t.Setenv("SOCKET", path)
			if tc.name == "timeout" {
				old := hasSessionProbeTimeout
				hasSessionProbeTimeout = 300 * time.Millisecond
				t.Cleanup(func() { hasSessionProbeTimeout = old })
			}
			live, err := SelectedRuntimeSessionExists(socket, "stale")
			if live || (err == nil) != tc.absent {
				t.Fatalf("probe = (%t, %v), want absence=%t", live, err, tc.absent)
			}
			if tc.name == "timeout" && !errors.Is(err, errTmuxTimeout) {
				t.Fatalf("timeout not preserved: %v", err)
			}
			if calls, err := os.ReadFile(path + ".calls"); err != nil || string(calls) != "called\n" {
				t.Fatalf("want one inventory, got %q (%v)", calls, err)
			}
		})
	}
}
