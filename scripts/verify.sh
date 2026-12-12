#!/usr/bin/env bash
set -euo pipefail
umask 077
cd "$(dirname "$0")/.."
if [[ -n "${PGBIN:-}" ]]; then
  export PATH="$PGBIN:$PATH"
elif ! command -v postgres >/dev/null; then
  for bin in /opt/homebrew/opt/postgresql@{18,17}/bin /usr/local/opt/postgresql@{18,17}/bin /usr/lib/postgresql/{18,17}/bin; do
    if [[ -x "$bin/postgres" ]]; then export PATH="$bin:$PATH"; break; fi
  done
fi
for tool in go age age-keygen postgres initdb pg_ctl pg_dump psql createdb; do
  command -v "$tool" >/dev/null || { echo "Missing $tool" >&2; exit 1; }
done
d=$(mktemp -d /tmp/addrloom.XXXXXXXX)
cleanup() {
  if [[ -f "$d/db/postmaster.pid" ]]; then
    pg_ctl -D "$d/db" -m fast -w stop >/dev/null || return 1
  fi
  rm -rf -- "$d"
}
trap cleanup EXIT
export GOWORK=off
go mod download
go mod verify
go vet ./...
go build -trimpath -o "$d/loomd" ./cmd/loomd
go build -trimpath -o "$d/loomkeys" ./cmd/loomkeys
go build -trimpath -o "$d/loomsign" ./cmd/loomsign
go build -trimpath -o "$d/loom" ./cmd/loom
age-keygen -o "$d/identity" 2>/dev/null
recipient=$(age-keygen -y "$d/identity")
"$d/loomkeys" generate demo 8 "$recipient" "$d/batch" 2>"$d/pin"
age -d -i "$d/identity" "$d/batch/keys.age" | "$d/loomkeys" prove demo >"$d/check" 2>"$d/pin2"
cmp "$d/check" "$d/batch/public.list"
cmp "$d/pin" "$d/pin2"
if "$d/loomkeys" generate demo 1 "$recipient" "$d/batch" 2>/dev/null; then exit 1; fi
echo 'Encrypted backup verified and overwrite rejected'
# Private socket only. Remove inherited Postgres service, host and authentication settings.
for name in ${!PG@}; do unset "$name"; done
export PGHOST="$d" PGUSER=loomtest PGDATABASE=postgres PGSSLMODE=disable
initdb -D "$d/db" -U "$PGUSER" --auth-local=trust --auth-host=reject --no-locale -E UTF8 >/dev/null
pg_ctl -D "$d/db" -l "$d/log" -o "-k $d -c listen_addresses=''" -w start >/dev/null
export ADDRLOOM_TEST_DIR="$d"
LOOM_TIMING=0 go test -skip '^Test(FinalityAndRetry|Renewal)$' -count=1 -race -cover -v ./...
"$d/loom" import demo "$d/batch/public.list" "$(awk '{print $2}' "$d/pin")"
"$d/loom" stats demo | grep -q '"Free":4,"Current":1,"Former":2,"Held":1'
"$d/loom" current demo alpha | grep -q '"RequestID":"third"'
"$d/loom" pause demo
if "$d/loom" current demo alpha 2>/dev/null; then exit 1; fi
"$d/loom" resume demo
# Exercise the documented application grants without giving the service DDL privileges.
psql -X -q -v ON_ERROR_STOP=1 -c 'CREATE ROLE loom_app LOGIN'
psql -X -q -v ON_ERROR_STOP=1 -f grants.sql
PGUSER=loom_app "$d/loom" current demo alpha | grep -q '"RequestID":"third"'
if PGUSER=loom_app "$d/loom" pause demo 2>/dev/null; then exit 1; fi
PGUSER=loom_app go test -count=1 -tags grants -run '^TestGrants$' .
createdb legacycheck
(
  export PGDATABASE=legacycheck
  psql -X -q -1 -v ON_ERROR_STOP=1 -f schema.sql -f grants.sql -f engine/schema.sql -f scripts/legacy.sql
  "$d/loom" import demo "$d/batch/public.list" "$(awk '{print $2}' "$d/pin")"
  "$d/loom" resume demo
  psql -X -q -1 -v ON_ERROR_STOP=1 -f engine/upgrade.sql
  createdb -T legacycheck unmigrated
  psql -X -q -1 -v ON_ERROR_STOP=1 -f engine/coverage.sql -f engine/grants.sql
  psql -XAt -v ON_ERROR_STOP=1 <<'SQL' | grep -qx t
SELECT ops=(SELECT jsonb_agg(to_jsonb(o)-'origin'-'last_send' ORDER BY id) FROM loom.operations o)
 AND moves=(SELECT jsonb_agg(m ORDER BY operation,leg) FROM loom.moves m)
 AND balances=(SELECT jsonb_agg(b ORDER BY account) FROM loom.balances b)
 AND events=(SELECT jsonb_agg(e ORDER BY seq) FROM loom.events e)
 AND expired=(SELECT jsonb_agg(x ORDER BY txid) FROM loom.expired x)
 AND 2=(SELECT count(*) FROM loom.attempts a JOIN loom.operations o ON a.operation=o.id AND a.txid=o.txid
 AND o.plan=a.plan AND o.signature=a.signature AND o.state=a.outcome)
 FROM public.before_upgrade;
SQL
  PGUSER=loom_app go test -count=1 -race -v -run '^TestLegacyDaemon$' ./engine
)
createdb walletcheck
(
  export PGDATABASE=walletcheck
  for migration in schema.sql grants.sql engine/schema.sql engine/upgrade.sql engine/coverage.sql engine/grants.sql; do
    psql -X -q -1 -v ON_ERROR_STOP=1 -f "$migration"
  done
  "$d/loom" import demo "$d/batch/public.list" "$(awk '{print $2}' "$d/pin")"
  "$d/loom" resume demo
  if [[ "${LOOM_TIMING:-}" == 1 ]]; then
    createdb -T walletcheck capacitycheck
    (
      export PGDATABASE=capacitycheck
      "$d/loomkeys" generate demo 2048 "$recipient" "$d/load" 2>"$d/loadpin"
      "$d/loom" import demo "$d/load/public.list" "$(awk '{print $2}' "$d/loadpin")"
      psql -X -q -1 -v ON_ERROR_STOP=1 <<'SQL'
UPDATE addrloom.slots SET state='current',owner_id='owner'||position,request_id='first'||position,actor='bench',reason='bench',targeted=false,height=1,hash=repeat('a',64),issued_at=now() WHERE position<=1024;
UPDATE addrloom.slots SET state='former' WHERE state='current';
UPDATE addrloom.slots a SET state='current',owner_id=b.owner_id,request_id='second'||a.position,previous=b.address,actor='bench',reason='bench',targeted=false,height=2,hash=repeat('b',64),issued_at=now() FROM addrloom.slots b WHERE a.position=b.position+1024 AND b.state='former';
SQL
      PGUSER=loom_app go test -count=1 -v -run '^TestFullPassTiming$' ./engine
    )
  fi
  createdb -T walletcheck hotcheck
  PGDATABASE=hotcheck PGUSER=loom_app go test -count=1 -race -v -run "^TestHotCycle$" ./engine
  createdb -T walletcheck snapshotcheck
  PGDATABASE=snapshotcheck psql -X -q -v ON_ERROR_STOP=1 -c "INSERT INTO loom.treasury_changes VALUES ('live/genesis/token/TMVQGm1qAQYVdetCeGRRkTWYYrLXuHK2HC/TDvSsdrNM5eeXNL3czpa6AxLDHZA9nwe9K/hash/1','new','case')"
  PGDATABASE=snapshotcheck PGUSER=loom_app go test -count=1 -race -run "^TestCoverage$" -v ./engine
  createdb -T walletcheck renewcheck
  PGDATABASE=renewcheck PGUSER=loom_app go test -count=2 -race -cover -run "^TestRenewal$" -v ./engine
  LOOM_TIMING=0 PGUSER=loom_app go test -count=1 -race -cover -shuffle=on -v ./engine
)
createdb restored
pg_dump --no-owner | psql -X -q -v ON_ERROR_STOP=1 -d restored >/dev/null
PGDATABASE=restored go test -count=1 -tags restore -run '^TestRestore$' .
echo 'Verified with a disposable PostgreSQL cluster'
# Maintenance is only possible with the operator role while paused.
(
  export PGDATABASE=walletcheck
  read -r hot cold < <(psql -XAt -F ' ' -c "SELECT split_part(identity,'/',4),split_part(identity,'/',5) FROM loom.chain")
  ref=$(psql -XAt -c "SELECT txid||'.'||log_index FROM loom.oversize")
  ret=$(psql -XAt -c "SELECT txid FROM loom.outflows")
  if "$d/loom" record-return demo "$ref" "$ret" case1 2>/dev/null; then exit 1; fi
  "$d/loom" pause demo
  if PGUSER=loom_app "$d/loom" record-return demo "$ref" "$ret" case1 2>/dev/null; then exit 1; fi
  "$d/loom" record-return demo "$ref" "$ret" case1
  if "$d/loom" record-return demo "$ref" "$ret" case2 2>/dev/null; then exit 1; fi
  "$d/loom" change-treasury demo "$hot" "$cold" "$cold" "$hot" case3
  psql -XAt -c 'SELECT count(*) FROM loom.treasury_changes' | grep -qx 1
)
createdb walletrestore
pg_dump -d walletcheck --no-owner | psql -X -q -v ON_ERROR_STOP=1 -d walletrestore >/dev/null
psql -X -At -d walletrestore -c "SELECT units FROM loom.balances WHERE account='available/owner'" | grep -qx 395
psql -X -At -d walletrestore -c "SELECT sum(units) FROM loom.balances" | grep -qx 0
echo 'Restored ledger matches the settled balance'
PGDATABASE=walletcheck bash scripts/restore-fingerprint.sh > "$d/original"
PGDATABASE=walletrestore bash scripts/restore-fingerprint.sh > "$d/restored"
diff -u "$d/original" "$d/restored"
echo 'Verified restored operations, signatures, assignments and ledger fingerprints'
