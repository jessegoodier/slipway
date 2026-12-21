#!/usr/bin/env bash
# Puts the pinned helm (HELM_VERSION in ci.yml, sum in images/base/scripts/sha256sums.txt) on the job's PATH.
set -euo pipefail
cd "$(dirname "$0")/../.."
v=$(sed -nE 's/^ +HELM_VERSION: "([0-9.]+)"$/\1/p' .github/workflows/ci.yml)
images/base/scripts/fetch-verified.sh "https://get.helm.sh/helm-v$v-linux-amd64.tar.gz" "$RUNNER_TEMP/helm.tgz"
mkdir -p "$RUNNER_TEMP/bin"
tar -xzf "$RUNNER_TEMP/helm.tgz" -C "$RUNNER_TEMP/bin" --strip-components=1 linux-amd64/helm
echo "$RUNNER_TEMP/bin" >> "$GITHUB_PATH"
