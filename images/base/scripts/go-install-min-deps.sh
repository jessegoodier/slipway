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
target=$1
shift
package=${target%@*}

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
cd "$tmp"
go mod init build.local/min-deps
for dep in "$@"; do go mod edit -require="$dep"; done
go get "$target"
go install -trimpath "$package"
