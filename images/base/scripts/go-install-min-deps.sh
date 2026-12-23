#!/bin/sh
# Usage: go-install-min-deps.sh <command package>@<version> <module>@<minimum version>...
# `go install` for a released Go command, with some of its dependencies raised to at least the given versions: for a
# CVE fixed in a dependency before the tool's own next release. The tool's source is the release, unmodified. Set
# GOBIN; needs go on PATH.
#
# The versions are minimums (Go picks the highest one any module requires), so when a later release of the tool already
# needs a newer dependency, the entry changes nothing and can be deleted. Every module is checked against Go's checksum
# database, as with `go install`.
set -eu
if [ "$#" -lt 2 ]; then
  echo "usage: $0 <package>@<version> <module>@<minimum version>..." >&2
  exit 2
fi
target=$1
shift
case "$target" in
  *@*) ;;
  *)
    echo "error: target must pin a version (<package>@<version>): $target" >&2
    exit 2
    ;;
esac
package=${target%@*}

# Never silently download an unverified Go toolchain if a dependency asks for a newer Go than the image pins.
export GOTOOLCHAIN=local

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
cd "$tmp"
go mod init build.local/min-deps
for dep in "$@"; do
  case "$dep" in
    *@*) ;;
    *)
      echo "error: dependency must pin a version (<module>@<version>): $dep" >&2
      exit 2
      ;;
  esac
  go mod edit -require="$dep"
done
go get "$target"
# Log resolved versions of the requested minimums so build logs show when an upstream release has caught up.
for dep in "$@"; do
  mod=${dep%@*}
  want=${dep#*@}
  got=$(go list -m -f '{{.Version}}' "$mod" 2>/dev/null || echo "unused")
  echo "min-dep: $mod requested=$want resolved=$got" >&2
done
go install -trimpath "$package"
