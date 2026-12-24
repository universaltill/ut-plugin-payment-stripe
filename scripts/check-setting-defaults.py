#!/usr/bin/env python3
"""Refuse a manifest whose setting default_value is not the JSON type its
declared type asks for (ut-docs#8235).

The marketplace answers HTTP 422 manifest_invalid for it (v1.11.0: a bool with
the string "false"). Types and rules: ut-cloud pkg/manifest/settings_v2.go.
An untyped setting is text here, stricter than the marketplace's legacy rule.

Usage: check-setting-defaults.py <manifest.json>...
"""
import json
import sys

TEXT = {"", "text", "secret", "endpoint"}
INTEGER = {"number", "percent", "money"}


def problem(s):
    t = s.get("type") or ""
    if t not in TEXT | INTEGER | {"bool", "choice", "list", "map"}:
        return f"unknown type {t!r}"
    if s.get("default_value") is None:
        return None
    v = s["default_value"]
    if t == "bool" and not isinstance(v, bool):
        return f"default_value {json.dumps(v)} must be a JSON true or false"
    if t in INTEGER and (isinstance(v, bool) or not isinstance(v, int)):
        return f"default_value {json.dumps(v)} must be a JSON whole number"
    if (t in TEXT or t == "choice") and not isinstance(v, str):
        return f"default_value {json.dumps(v)} must be a JSON string"
    if t == "choice" and not s.get("options_ask") and v not in [o.get("value") for o in s.get("options") or []]:
        return f"default_value {json.dumps(v)} is not one of its options"
    if t == "list":
        return "a list cannot have a default_value"
    if t == "map" and not isinstance(v, dict):
        return f"default_value {json.dumps(v)} must be a JSON object"
    return None


def main(paths):
    bad = 0
    for path in paths:
        with open(path, encoding="utf-8") as f:
            settings = json.load(f).get("settings") or []
        for s in settings:
            msg = problem(s)
            if msg:
                bad += 1
                print(f"FAIL: {path}: setting {s.get('key')!r}: {msg}")
    return 1 if bad else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:] or ["manifest.json"]))
