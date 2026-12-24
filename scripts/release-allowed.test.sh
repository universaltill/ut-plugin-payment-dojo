#!/usr/bin/env bash
# While RELEASE_HOLD exists: no tag, no GitHub release, no upload.
set -uo pipefail
cd "$(dirname "$0")/.."
tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
fail=0
say() { if [ "$2" = y ]; then echo "ok   [$1]"; else echo "FAIL [$1]"; fail=1; fi; }
mkdir -p "$tmp/scripts"; cp scripts/release-allowed.sh scripts/publish.sh manifest.json "$tmp" 2>/dev/null
cp scripts/release-allowed.sh scripts/publish.sh "$tmp/scripts/"
"$tmp/scripts/release-allowed.sh" >/dev/null 2>&1 && r=y || r=n; say "no hold file: allowed" $r
echo "why" > "$tmp/RELEASE_HOLD"
"$tmp/scripts/release-allowed.sh" >/dev/null 2>&1 && r=n || r=y; say "hold file: refused" $r
out=$(MARKETPLACE_BASE_URL=http://127.0.0.1:9 MARKETPLACE_UPLOAD_TOKEN=made-up "$tmp/scripts/publish.sh" 2>&1) && r=n || r=y
grep -q "on hold" <<<"$out" || r=n; say "publish.sh refuses before it uploads" $r
python3 - <<'PY' && r=y || r=n
import sys
at = open(".github/workflows/auto-tag-release.yml").read()
rel = open(".github/workflows/release.yml").read()
ok = at.index("scripts/release-allowed.sh") < at.index("git tag -a") and "if: steps.hold.outputs.allowed == 'true'" in at \
    and rel.index("scripts/release-allowed.sh") < rel.index("gh release create") < rel.index("scripts/publish.sh\n")
sys.exit(0 if ok else 1)
PY
say "both workflows ask before they tag, release or upload" $r
exit $fail
