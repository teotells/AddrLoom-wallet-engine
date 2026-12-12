#!/usr/bin/env bash
# Never touch an existing deployment or its volumes.
set -euo pipefail
cd "$(dirname "$0")/.."
export COMPOSE_PROJECT_NAME="loomverify-$$-$RANDOM"
export LOOM_PORT="${LOOM_PORT:-18083}"
trap 'docker compose down -v' EXIT
if [[ "${LOOM_PREBUILT:-}" != 1 ]]; then docker compose build; fi
docker compose up --wait --no-build
python3 scripts/demo.py
before=$(docker compose exec -T db psql -U sandbox -d sandbox -Atc "SELECT md5(string_agg(id::text||state,',' ORDER BY id)) FROM loom.operations")
test -n "$before"
docker compose stop
docker compose up --wait --no-build
curl -fsS --retry 10 --retry-all-errors --retry-delay 1 "http://127.0.0.1:$LOOM_PORT/ready"
after=$(docker compose exec -T db psql -U sandbox -d sandbox -Atc "SELECT md5(string_agg(id::text||state,',' ORDER BY id)) FROM loom.operations")
test "$before" = "$after"
python3 scripts/demo.py
