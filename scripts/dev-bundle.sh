#!/usr/bin/env bash
# LOCAL DEBUG ONLY. Builds an importable dev bundle of the plugin:
#   dist/bin/<plugin-id>_<version>-dev<N>_universal.tar.gz
# - the manifest in the bundle gets version "<manifest version>-dev<N>" and
#   min_pos_version "0.36.3" (a debug till reports version "dev", which reads
#   as 0 and would refuse any newer minimum). The repo's manifest.json is NOT
#   touched. The bundle is unsigned: import it with the debug-only
#   skip_signature field (devplugins build).
# - There are no dev link hosts and no dev build tag:
#   the Dojo card draws no link or QR, so the
#   wasm is the same as the release build.
# Usage: scripts/dev-bundle.sh [N]   (default N=1)
set -euo pipefail
cd "$(dirname "$0")/.."
N="${1:-1}"
scripts/build.sh
ID=$(python3 -c "import json;print(json.load(open('manifest.json'))['id'])")
BASE=$(python3 -c "import json;print(json.load(open('manifest.json'))['version'])")
VERSION="${BASE}-dev${N}"
STAGE=$(mktemp -d)
trap 'rm -rf "$STAGE"' EXIT
python3 - "$VERSION" "$STAGE/manifest.json" <<'PY'
import json, sys
m = json.load(open("manifest.json"))
m["version"] = sys.argv[1]
m["min_pos_version"] = "0.36.3"
json.dump(m, open(sys.argv[2], "w"), indent=2, ensure_ascii=False)
PY
cp -R bin locales README.md "$STAGE/"
OUT="dist/bin/${ID}_${VERSION}_universal.tar.gz"
mkdir -p dist/bin
COPYFILE_DISABLE=1 tar -czf "$OUT" -C "$STAGE" manifest.json README.md bin locales
echo "dev bundle $OUT (version $VERSION, unsigned)"
