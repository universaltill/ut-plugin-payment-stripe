#!/usr/bin/env bash
# LOCAL DEBUG ONLY. Builds an importable dev bundle of the plugin:
#   dist/bin/<plugin-id>_<version>-dev<N>_universal.tar.gz
# - the wasm is built by scripts/build.sh with UT_DEV_INSTALL=1 (accepts the
#   fake Stripe's https link on 127.0.0.1; a release build never does);
# - the manifest in the bundle gets version "<manifest version>-dev<N>" and
#   min_pos_version "0.36.3" (a debug till reports version "dev", which reads
#   as 0 and would refuse any newer minimum). The repo's manifest.json is NOT
#   touched. link_hosts also gets $UT_DEV_LINK_HOSTS (default 127.0.0.1: the fake Stripe, plus its LAN address when a phone scans; only a devplugins till accepts them). The bundle is unsigned: import it with the debug-only
#   skip_signature field (devplugins build).
# Usage: scripts/dev-bundle.sh [N]   (default N=1)
set -euo pipefail
cd "$(dirname "$0")/.."
N="${1:-1}"
UT_DEV_INSTALL=1 scripts/build.sh
ID=$(python3 -c "import json;print(json.load(open('manifest.json'))['id'])")
BASE=$(python3 -c "import json;print(json.load(open('manifest.json'))['version'])")
VERSION="${BASE}-dev${N}"
STAGE=$(mktemp -d)
trap 'rm -rf "$STAGE"' EXIT
# Connect Stripe is dark in the release manifest: merge its surface
# (connect-manifest.json) and switch its flag on, for this debug bundle only.
python3 scripts/connect-manifest.py manifest.json connect-manifest.json > "$STAGE/merged.json"
python3 - "$VERSION" "$STAGE/manifest.json" "$STAGE/merged.json" <<'PY'
import json, sys
m = json.load(open(sys.argv[3]))
for s in m["settings"]:
    if s["key"] == "stripe_app_connect":
        s["default_value"] = True
m["version"] = sys.argv[1]
m["min_pos_version"] = "0.36.3"
# the fake Stripe listens on 127.0.0.1: a devplugins till (and only that build) accepts it as a link host
import os
m["link_hosts"] = list(m.get("link_hosts", [])) + os.environ.get("UT_DEV_LINK_HOSTS", "127.0.0.1").split()
json.dump(m, open(sys.argv[2], "w"), indent=2, ensure_ascii=False)
PY
rm -f "$STAGE/merged.json"
cp -R bin locales README.md "$STAGE/"
OUT="dist/bin/${ID}_${VERSION}_universal.tar.gz"
mkdir -p dist/bin
COPYFILE_DISABLE=1 tar -czf "$OUT" -C "$STAGE" manifest.json README.md bin locales
echo "dev bundle $OUT (version $VERSION, dev install hosts, unsigned)"
