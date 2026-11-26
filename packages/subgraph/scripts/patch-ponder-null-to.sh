#!/usr/bin/env bash
# Hotfix for ponder 0.13.x.
#
# Base (OP stack) deposit transactions (type 0x7e) can come back from the RPC without a `to`
# field. ponder 0.13 rejects them with "'transaction.to' is a required property", so the
# indexer crash-loops as soon as it reaches such a block (Base block 53737817 onwards).
#
# Upstream fixed this in ponder-sh/ponder#2171 (released in 0.15) by coercing an undefined
# `to` to null for transactions and receipts. This script applies the same change to the
# installed ponder build. The sync-store `to` columns are already nullable (contract creations
# have to = null), and the build id is not affected, so an existing index resumes normally.
#
# Remove this script (and its Dockerfile step) once ponder is upgraded to >= 0.15.
#
# Usage: patch-ponder-null-to.sh [repo root, default /river]
set -euo pipefail

ROOT="${1:-/river}"
TX_THROW="throw new Error(\"'transaction.to' is a required property\");"
RC_THROW="throw new Error(\"'receipt.to' is a required property\");"

shopt -s nullglob
candidates=(
    "$ROOT"/node_modules/.bun/ponder@*/node_modules/ponder/dist/esm/utils/rpc.js
    "$ROOT"/node_modules/ponder/dist/esm/utils/rpc.js
    "$ROOT"/packages/subgraph/node_modules/ponder/dist/esm/utils/rpc.js
)
declare -A seen=()
files=()
for f in "${candidates[@]}"; do
    [ -e "$f" ] || continue
    real="$(realpath "$f")"
    if [ -z "${seen[$real]:-}" ]; then
        seen[$real]=1
        files+=("$real")
    fi
done

if [ "${#files[@]}" -eq 0 ]; then
    echo "patch-ponder-null-to: no ponder dist/esm/utils/rpc.js found under $ROOT" >&2
    exit 1
fi

for f in "${files[@]}"; do
    if ! grep -qF "$TX_THROW" "$f" || ! grep -qF "$RC_THROW" "$f"; then
        echo "patch-ponder-null-to: expected checks not found in $f (ponder version changed?)" >&2
        exit 1
    fi
    sed -i \
        -e "s/throw new Error(\"'transaction\.to' is a required property\");/transaction.to = null;/" \
        -e "s/throw new Error(\"'receipt\.to' is a required property\");/receipt.to = null;/" \
        "$f"
    if grep -qF "$TX_THROW" "$f" || grep -qF "$RC_THROW" "$f" ||
        ! grep -qF "transaction.to = null;" "$f" || ! grep -qF "receipt.to = null;" "$f"; then
        echo "patch-ponder-null-to: patch did not apply cleanly to $f" >&2
        exit 1
    fi
    node --check "$f"
    echo "patch-ponder-null-to: patched $f"
done
