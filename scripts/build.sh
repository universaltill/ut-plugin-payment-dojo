#!/usr/bin/env bash
# Builds the WASI module the till executes in-process (ADR-0001).
# No key and no provider URL is built into the module: the cloud holds the Dojo key.
set -euo pipefail
cd "$(dirname "$0")/.."
GOOS=wasip1 GOARCH=wasm go build -o bin/plugin.wasm ./src
echo "built bin/plugin.wasm ($(wc -c < bin/plugin.wasm | tr -d ' ') bytes)"
