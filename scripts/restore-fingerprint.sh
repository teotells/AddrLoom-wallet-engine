#!/usr/bin/env bash
# Run with writers stopped on each side. Never print plan, signature or owner data.
set -euo pipefail
export PGOPTIONS="-c default_transaction_read_only=on -c timezone=UTC -c datestyle=ISO"
for t in addrloom.pools addrloom.slots loom.chain loom.blocks loom.operations loom.events loom.moves loom.balances loom.expired loom.attempts loom.retries loom.broadcasts loom.deposit_blocks loom.oversize loom.outflows loom.returns loom.quarantine loom.treasury_changes; do
  digest=$(psql -XqAt -v ON_ERROR_STOP=1 -c "COPY (SELECT to_jsonb(row_data)::text FROM $t row_data ORDER BY to_jsonb(row_data)::text COLLATE \"C\") TO STDOUT" | sha256sum)
  printf '%s %s\n' "$t" "${digest%% *}"
done
