#!/usr/bin/env bash
# Build the fixtures with the unextended CLI and compare the behaviors in
# their IR with the registry exposed by json-schema.
set -euo pipefail

cli="$1"
out="$(mktemp -d "${TMPDIR:-/tmp}/superschematic-cli-smoke.XXXXXX")"
trap 'rm -rf "$out"' EXIT

ts=internal/loader/tsreader/testdata/services
data=loader/testdata/services
for fixture in fixture-db fixture-api fixture-general; do
  "$cli" build "$ts/$fixture" --out "$out"
done
for fixture in fixture-db-json fixture-general-yaml fixture-behaviors-json; do
  "$cli" build "$data/$fixture" --out "$out"
done

for fixture in behaviors cross-instance rollups reactions variants staterules \
    approvals numbering timers workqueue commerce derived; do
  "$cli" build "$data/fixture-$fixture-json" --emit-ir --out "$out" >>"$out/behaviors-ir.json"
done
for fixture in seats schedules pool; do
  "$cli" build "$ts/fixture-$fixture-db" --emit-ir --out "$out" >>"$out/behaviors-ir.json"
done
"$cli" build "$data/fixture-commerce-currency-json" --emit-ir --out "$out" >"$out/commerce-currency-ir.json"
if ! grep -q '"name": "Finance.Currency"' "$out/commerce-currency-ir.json"; then
  echo "cli-smoke: the commerce currency fixture's IR names no Finance.Currency" >&2
  exit 1
fi

"$cli" json-schema >"$out/schema-file.json"
for behavior in Workflow Comments Revisions Dependencies Rollups Reactions Constants \
    StateRules Approvals Numbering Timers Derived Provenance Lease Assignment Presence \
    Blueprint Budget Retries Stock Calendar Holds Payments Seats Reconcile Schedules Pool; do
  if ! grep -q "\"name\": \"$behavior\"" "$out/behaviors-ir.json" ||
     ! grep -q "\"const\": \"$behavior\"" "$out/schema-file.json"; then
    echo "cli-smoke: the core binary does not carry behavior $behavior" >&2
    exit 1
  fi
done
for behavior in Links Search Queue Branches; do
  if grep -q "\"const\": \"$behavior\"" "$out/schema-file.json"; then
    echo "cli-smoke: json-schema admits unregistered behavior $behavior" >&2
    exit 1
  fi
done
