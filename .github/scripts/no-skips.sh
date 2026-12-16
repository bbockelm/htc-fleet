#!/usr/bin/env bash
# Run verbose Go tests, and fail if any was skipped or none ran.
#
#   no-skips.sh COMMAND...
set -euo pipefail
log=$(mktemp)
"$@" 2>&1 | tee "$log"
if grep -- '--- SKIP' "$log"; then echo "::error::tests were skipped"; exit 1; fi
grep -q -- '^--- PASS' "$log" || { echo "::error::no test ran"; exit 1; }
