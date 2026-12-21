#!/usr/bin/env bash
# Builds the WASI module the till executes in-process (ADR-0001).
# UT_DEV_INSTALL=1 adds the build tag devinstall (the Connect Stripe panel then
# also draws an https install link on a non-stripe.com host, for the local
# debug till's fake Stripe). Never set it for a release (scripts/dev-bundle.sh
# is the only caller that does).
set -euo pipefail
cd "$(dirname "$0")/.."
tags=()
if [ "${UT_DEV_INSTALL:-}" = "1" ]; then tags=(-tags devinstall); fi
GOOS=wasip1 GOARCH=wasm go build ${tags[@]+"${tags[@]}"} -o bin/plugin.wasm ./src
echo "built bin/plugin.wasm ($(wc -c < bin/plugin.wasm | tr -d ' ') bytes)${tags[*]:+ [dev install hosts]}"
