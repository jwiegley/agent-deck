#!/usr/bin/env bash
set -euo pipefail

# Resolve populated build caches before replacing the caller's HOME.
gocache=$(go env GOCACHE)
gomodcache=$(go env GOMODCACHE)
# The sandbox root is the tests' TMPDIR, and its name is kept short. Upstream's
# tests run in CI with TMPDIR=/tmp and build paths under t.TempDir(), which
# repeats the test's name: a tmux socket there must fit the 107 bytes of a
# Unix socket path (TestLaunchJSON_FolderNotTrustedWarning puts one under
# <TempDir>/tmux/tmux-<uid>/default), and a longer root failed those tests
# with "File name too long".
sandbox=$(mktemp -d /tmp/adt.XXXXXX)
trap 'rm -rf -- "$sandbox"' EXIT
sandbox=$(cd "$sandbox" && pwd -P)
mkdir -p "$sandbox/home" "$sandbox/tmux"

# tmux falls back to the account's login shell when SHELL is unset, and a
# login shell reading the empty sandbox HOME may prompt (zsh-newuser-install
# consumes the first keystroke of a typed command). Pin the shell the tests
# are written against.
bash_path=$(command -v bash)

if [[ $# -eq 0 ]]; then
    # The full suite also gets the timing allowance upstream CI gives it
    # (.github/workflows/go-test.yml, step "Run tests": PERF_BUDGET_MULTIPLIER
    # '2.0'). TestPerf_* budgets are small multiples of a local -race median,
    # and with the whole suite competing for the CPUs they can fail on load
    # alone. A value the caller sets wins; an empty one counts as unset, as it
    # does in testutil. A targeted run keeps the strict 1.0.
    : "${PERF_BUDGET_MULTIPLIER:=2.0}"
fi

# Leave XDG unset so tests that replace HOME also isolate their XDG paths.
test_env=(
    "PATH=$PATH"
    "HOME=$sandbox/home"
    "USERPROFILE=$sandbox/home"
    "TMPDIR=$sandbox"
    "TMP=$sandbox"
    "TEMP=$sandbox"
    "TMUX_TMPDIR=$sandbox/tmux"
    "GOENV=off"
    "GOCACHE=$gocache"
    "GOMODCACHE=$gomodcache"
    "LANG=en_US.UTF-8"
    "SHELL=$bash_path"
)
# Toolchain settings and the test knobs: PERF_BUDGET_MULTIPLIER (the
# caller's, or the full suite's default above) and tools/visualcheck's binary
# and sandbox switches.
for name in GOTOOLCHAIN GOFLAGS CGO_ENABLED CC CXX SDKROOT DEVELOPER_DIR MACOSX_DEPLOYMENT_TARGET CI GITHUB_ACTIONS \
    PERF_BUDGET_MULTIPLIER VISUALCHECK_BINARY VISUALCHECK_KEEP_SANDBOX; do
    if [[ ${!name+x} ]]; then
        test_env+=("$name=${!name}")
    fi
done
status=0
run_tests() {
    local rc
    env -i "${test_env[@]}" go test "$@" || {
        rc=$?
        # Finish the partition, but never let a later pass mask a failure.
        if ((status == 0)); then status=$rc; fi
    }
}

if [[ $# -gt 0 ]]; then
    run_tests "$@"
else
    # Match .github/workflows/go-test.yml session-a/b/c. The session
    # package outgrew one 20m race run; keep the same deadline per shard.
    # List with the race build tags, and fail if enumeration fails.
    packages=$(env -i "${test_env[@]}" go list -race ./...)
    session=()
    rest=()
    while IFS= read -r pkg; do
        case "$pkg" in
            */internal/session | */internal/session/*) session+=("$pkg") ;;
            *) rest+=("$pkg") ;;
        esac
    done <<< "$packages"
    if ((${#session[@]} == 0 || ${#rest[@]} == 0)); then
        echo "scripts/test.sh: incomplete package list" >&2
        exit 1
    fi
    set -- -race -count=1 -timeout 20m
    run_tests "$@" "${rest[@]}"
    run_tests "$@" -run '^Test[A-C]' "${session[@]}"
    run_tests "$@" -run '^Test[D-I]' "${session[@]}"
    # The complement also covers examples, fuzz seeds and new names.
    run_tests "$@" -skip '^Test[A-I]' "${session[@]}"
fi
# tools/visualcheck leaves its contact sheet, report and redraw frames in
# $TMPDIR/visualcheck-artifacts for a reviewer to judge a DIFF. Move them out
# of the sandbox before it is removed, but only when the run failed.
artifact_tmp=${TMPDIR:-/tmp}
if [[ $status -ne 0 && -d $sandbox/visualcheck-artifacts ]] &&
    kept=$(mktemp -d "${artifact_tmp%/}/agent-deck-test-artifacts.XXXXXX") &&
    mv -- "$sandbox/visualcheck-artifacts" "$kept/"; then
    echo "scripts/test.sh: kept visualcheck artifacts in $kept/visualcheck-artifacts" >&2
fi
exit "$status"
