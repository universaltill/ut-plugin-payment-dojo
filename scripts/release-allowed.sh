#!/usr/bin/env bash
# Exit 0: a release may be made. Exit 1: RELEASE_HOLD exists, and why.
# Used by auto-tag-release.yml, release.yml and scripts/publish.sh.
set -euo pipefail
cd "$(dirname "$0")/.."
if [ -e RELEASE_HOLD ]; then
  echo "Releases are on hold:" >&2
  cat RELEASE_HOLD >&2
  exit 1
fi
