#!/bin/sh
set -eu

go_binary=${1:?Go executable required}
version=${2:?Engram version required}
module="github.com/Gentleman-Programming/engram/v3@$version"
export GOWORK=off
# go list alone resolves metadata but can return an empty Dir on a cold cache.
"$go_binary" mod download -json "$module" >/dev/null
dir=$("$go_binary" list -m -f '{{.Dir}}' "$module")
if [ -z "$dir" ] || [ ! -d "$dir/cmd/engram" ]; then
    printf 'Could not locate Engram %s sources.\n' "$version" >&2
    exit 1
fi
printf '%s\n' "$dir"
