package tmux

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"syscall"
	"testing"
	"time"
)

// A PID may be reused before TERM or during its grace period. The fork's
// authority is the captured process lifetime, not the current command name.
// Exercise both entry points with inert handles: no signal reaches the OS.
func TestEscalationUsesOnlyCapturedLifetime(t *testing.T) {
	for _, entry := range []string{"respawn", "synchronous"} {
		for _, tc := range []struct {
			name       string
			goneBefore os.Signal
			want       []os.Signal
		}{
			{"gone-before-term", syscall.SIGTERM, nil},
			{"gone-before-kill", syscall.SIGKILL, []os.Signal{syscall.SIGTERM}},
			{"same-lifetime", nil, []os.Signal{syscall.SIGTERM, syscall.SIGKILL}},
		} {
			t.Run(entry+"/"+tc.name, func(t *testing.T) {
				const pid = 4242
				// The raw PID entry point also checks liveness and command
				// ownership. Keep both probes independent of the host PID table.
				if entry == "synchronous" {
					zero := pidSignalZero
					pidSignalZero = func(int) error { return nil }
					t.Cleanup(func() { pidSignalZero = zero })
					dir := t.TempDir()
					if err := os.WriteFile(filepath.Join(dir, "ps"), []byte("#!/bin/sh\necho sleep\n"), 0o700); err != nil {
						t.Fatal(err)
					}
					t.Setenv("PATH", dir)
				}
				var got []os.Signal
				alive, closes := true, 0
				handle := &processIdentityHandle{
					signalFn: func(sig os.Signal) (bool, error) {
						if sig == tc.goneBefore {
							alive = false
							return false, syscall.ESRCH
						}
						got = append(got, sig)
						if sig == syscall.SIGKILL {
							alive = false
						}
						return true, nil
					},
					aliveFn: func() (bool, error) { return alive, nil },
					closeFn: func() error { closes++; return nil },
				}
				id := ProcessIdentity{PID: pid, StartToken: "captured", handle: handle}
				capture, signal, probe := processCaptureIdentityFn, processSignalIdentityFn, processIdentityAliveFn
				t.Cleanup(func() {
					processCaptureIdentityFn, processSignalIdentityFn, processIdentityAliveFn = capture, signal, probe
				})
				processCaptureIdentityFn = func(n int) (ProcessIdentity, error) {
					if n != pid || entry != "synchronous" {
						return ProcessIdentity{}, errors.New("unexpected capture")
					}
					return id, nil
				}
				processSignalIdentityFn = func(target ProcessIdentity, sig os.Signal) (bool, error) {
					if target != id {
						t.Fatalf("signal addressed to different lifetime: %+v", target)
					}
					return target.handle.signal(sig)
				}
				processIdentityAliveFn = func(target ProcessIdentity) (bool, error) { return target.handle.alive() }
				if entry == "respawn" {
					(&Session{}).ensureProcessesDead([]ProcessIdentity{id}, nil)
				} else if err := EnsurePIDsDead([]int{pid}, time.Millisecond); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(got, tc.want) || closes != 1 {
					t.Fatalf("signals %v, closes %d; want %v, one close", got, closes, tc.want)
				}
			})
		}
	}
}
