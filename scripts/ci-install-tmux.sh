#!/usr/bin/env bash
# Build a fixed tmux for CI and isolated verification. tmux <3.6 built with
# utempter can lose SIGCHLD and leave dead panes without exit status:
# https://github.com/tmux/tmux/issues/4559
set -euo pipefail

if [[ $# -ne 1 || "$1" != /* ]]; then
    echo "usage: $0 <absolute-install-prefix>" >&2
    exit 2
fi
prefix=$1
version=3.8
sha256=e79c699c7e949dccd0a4a125e17b8d1261e311b16979dbc8eb34542f3966d82e
work=$(mktemp -d "${TMPDIR:-/tmp}/agent-deck-tmux.XXXXXX")
trap 'rm -rf -- "$work"' EXIT

curl --fail --location --silent --show-error \
    "https://github.com/tmux/tmux/releases/download/${version}/tmux-${version}.tar.gz" \
    -o "$work/tmux.tar.gz"
printf '%s  %s\n' "$sha256" "$work/tmux.tar.gz" | sha256sum --check --status
mkdir "$work/src"
tar -xzf "$work/tmux.tar.gz" -C "$work/src" --strip-components=1
cd "$work/src"
./configure --prefix="$prefix" --enable-utempter >/dev/null
make -s -j2
make -s install
"$prefix/bin/tmux" -V
