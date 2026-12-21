#!/usr/bin/env bash
# Usage: image-exists.sh <image:tag>. Status 0: the registry has it. 1: it says that it doesn't. Any other answer, such as a
# network or login error, stops the whole step, because guessing "missing" would push over a published version.
set -euo pipefail
if out=$(docker buildx imagetools inspect "$1" 2>&1); then exit 0; fi
case $out in
    *"not found"* | *"manifest unknown"* | *"name unknown"*) exit 1 ;;
esac
echo "::error::can't tell whether $1 exists: $out" >&2
kill -TERM "$PPID"
exit 2
