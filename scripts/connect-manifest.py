#!/usr/bin/env python3
"""Merge connect-manifest.json (the Connect Stripe surface, dark) into a
manifest. Usage: connect-manifest.py <manifest.json> <connect-manifest.json>
prints the merged manifest. Used only by scripts/dev-bundle.sh; the same merge
is pinned in src/darkgate_test.go (connectManifest)."""
import json
import sys

m = json.load(open(sys.argv[1]))
f = json.load(open(sys.argv[2]))
m["min_pos_version"] = f["min_pos_version"]
m["permissions"] = m["permissions"] + [p for p in f["permissions"] if p not in m["permissions"]]
for e in m["entries"]:
    if e["key"] in f["entry_config"]:
        e["config"] = f["entry_config"][e["key"]]
m["entries"] = m["entries"] + f["entries"]
m["settings"] = m["settings"] + f["settings"]
m["hooks"] = m["hooks"] + f["hooks"]
m["link_hosts"] = f["link_hosts"]
json.dump(m, sys.stdout, indent=2, ensure_ascii=False)
print()
