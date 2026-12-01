#!/usr/bin/env bash
# Tests scripts/publish.sh's test_only gate (ut-docs#6988, copied from the
# Deliverect plugin's P1 gate; reviewer I5) without any
# network: it runs a copy of the script in a throwaway directory that has a
# manifest and no dist/, so a build that passes the gate stops at the missing
# artifact before curl is ever reached.
set -euo pipefail
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/scripts"
cp scripts/publish.sh "$tmp/scripts/"
fail=0

run() { # <test_only json value> <channel> -> prints the script's output
  python3 -I - "$tmp/manifest.json" "$1" <<'PY'
import json, sys
m = json.load(open("manifest.json"))
v = sys.argv[2]
if v == "absent":
    m.pop("test_only", None)
else:
    m["test_only"] = json.loads(v)
json.dump(m, open(sys.argv[1], "w"))
PY
  (MARKETPLACE_BASE_URL=https://marketplace.invalid MARKETPLACE_CHANNEL="$2" bash "$tmp/scripts/publish.sh" 2>&1) || true
}

expect() { # <name> <output> <substring>
  if [[ "$2" != *"$3"* ]]; then echo "FAIL $1: want '$3', got: $2"; fail=1; else echo "ok $1"; fi
}

expect "test_only to stable is refused" "$(run true stable)" "never published to the 'stable' channel"
expect "test_only to an unknown channel is refused" "$(run true production)" "never published"
expect "test_only to beta passes the gate" "$(run true beta)" "missing (run scripts/package.sh)"
expect "test_only to alpha passes the gate" "$(run true alpha)" "missing (run scripts/package.sh)"
expect "a released build to stable passes the gate" "$(run false stable)" "missing (run scripts/package.sh)"
expect "no test_only key to stable passes the gate" "$(run absent stable)" "missing (run scripts/package.sh)"
expect "no channel given defaults to beta, which passes the gate" "$(run true '')" "missing (run scripts/package.sh)"
expect "a non-boolean test_only is refused" "$(run '"yes"' stable)" "cannot read test_only"
[ "$fail" -eq 0 ] || exit 1
echo "ok: publish.sh test_only gate"
