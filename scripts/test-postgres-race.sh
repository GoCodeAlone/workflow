#!/usr/bin/env bash
# Run the named real PostgreSQL regression tests on a fresh, unprivileged,
# socket-only cluster using the official hosted-runner's native PostgreSQL.
# No preexisting database, host service, Docker, or installation is used.
set -euo pipefail

verify_receipt() {
  # Exact package + test identities matter: unrelated successes, missing
  # executions, skipped tests, and duplicate/replayed test events are invalid.
  jq -s -e '
    [
      ["github.com/GoCodeAlone/workflow/pkg/postgreslock", "TestOwnedSessionLive"],
      ["github.com/GoCodeAlone/workflow/pkg/postgreslock", "TestSharedNativeSessionLive"],
      ["github.com/GoCodeAlone/workflow/pkg/postgreslock", "TestCanceledOperationWaitersLive"],
      ["github.com/GoCodeAlone/workflow/module", "TestPostgresIaCStateStore_OwnedSessionLive"],
      ["github.com/GoCodeAlone/workflow/module", "TestCleanupPending_PostgresLifecycleLiveRoundTrip"],
      ["github.com/GoCodeAlone/workflow/module", "TestTenantScopedStatementIsolationPostgres"],
      ["github.com/GoCodeAlone/workflow/store", "TestMigratorOwnedSessionLive"],
      ["github.com/GoCodeAlone/workflow/store", "TestMigratorCanceledWaiterLive"],
      ["github.com/GoCodeAlone/workflow/store", "TestMigratorLostUnlockLive"],
      ["github.com/GoCodeAlone/workflow/store", "TestMigratorInterruptedUnlockLive"],
      ["github.com/GoCodeAlone/workflow/store", "TestMigratorRollbackReceiptLive"],
      ["github.com/GoCodeAlone/workflow/store", "TestMigratorConcurrentContendersLive"]
    ] as $required
    | . as $events
    | all($required[];
        . as $case
        | ([$events[] | select(.Package == $case[0] and .Test == $case[1] and .Action == "run")] | length) == 1
          and ([$events[] | select(.Package == $case[0] and .Test == $case[1] and .Action == "pass")] | length) == 1)
      and all(($required | map(.[0]) | unique)[];
        . as $package
        | ([$events[] | select(.Package == $package and .Test == null and .Action == "pass")] | length) == 1)
      and ([$events[] | select(.Action == "skip" or .Action == "fail")] | length) == 0
  ' "$1" >/dev/null
}

# Receipt verification is deliberately usable with synthetic fixtures or
# historical JSON without starting or connecting to any database.
if [[ "${1:-}" == "--verify-receipt" && $# -eq 2 ]]; then
  verify_receipt "$2"
  exit
fi

if [[ $# -ne 1 || ! "$1" =~ ^[1-9][0-9]$ ]]; then
  echo "usage: $0 <expected PostgreSQL major> | --verify-receipt <go-test.jsonl>" >&2
  exit 2
fi
major="$1"
pgbin="/usr/lib/postgresql/${major}/bin"
for binary in postgres initdb pg_ctl psql; do
  if [[ ! -x "$pgbin/$binary" ]]; then
    echo "Missing expected native PostgreSQL $major executable: $binary" >&2
    exit 1
  fi
done
if [[ "$(id -u)" == 0 || "$("$pgbin/postgres" --version)" != "postgres (PostgreSQL) ${major}."* ]]; then
  echo "Refusing root or unexpected PostgreSQL binary version" >&2
  exit 1
fi
command -v jq >/dev/null
command -v go >/dev/null

# Do not inherit a developer/runner database connection. No credential is
# needed: only the current OS user can access the mode-0700 socket directory.
unset POSTGRES_TEST_URL PG_URL PGHOST PGHOSTADDR PGPORT PGDATABASE PGUSER PGPASSWORD
unset PGPASSFILE PGSERVICE PGSERVICEFILE PGOPTIONS PGSSLMODE PGCONNECT_TIMEOUT PGDATA
umask 077
fixture="$(mktemp -d /tmp/workflow-pg-race.XXXXXXXX)"
data="$fixture/data"
socket="$fixture/socket"
result="$fixture/results.jsonl"
mkdir -m 0700 "$socket"

cleanup() {
  local status=$?
  trap - EXIT
  # Stop only the private data directory this invocation initialized.
  # Never remove a potentially running server's files after failed shutdown.
  if [[ -f "$data/postmaster.pid" ]]; then
    if ! "$pgbin/pg_ctl" -D "$data" -m fast -w -t 20 stop >/dev/null; then
      echo "Refusing to remove fixture after failed owned PostgreSQL cleanup" >&2
      exit 1
    fi
  fi
  if [[ ! "$fixture" =~ ^/tmp/workflow-pg-race\.[[:alnum:]]+$ || ! -d "$fixture" || -L "$fixture" ]]; then
    echo "Refusing to remove unexpected fixture directory" >&2
    exit 1
  fi
  rm -rf -- "$fixture"
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

"$pgbin/initdb" -D "$data" --username=workflow_pg_ci --no-locale --encoding=UTF8 --auth=trust >/dev/null
# The fresh cluster never listens on TCP. Explicitly reject host auth as
# defense in depth, and permit local trust only inside this private socket dir.
printf '%s\n' 'local all all trust' 'host all all 0.0.0.0/0 reject' 'host all all ::/0 reject' > "$data/pg_hba.conf"
{
  printf "\nlisten_addresses = ''\n"
  printf "unix_socket_directories = '%s'\n" "$socket"
  printf "unix_socket_permissions = 0700\nport = 5432\nmax_connections = 32\n"
} >> "$data/postgresql.conf"
if ! "$pgbin/pg_ctl" -D "$data" -l "$fixture/server.log" -w -t 30 start >/dev/null; then
  tail -n 80 "$fixture/server.log" >&2 || true
  exit 1
fi
psql=("$pgbin/psql" -X -w -h "$socket" -p 5432 -U workflow_pg_ci -d postgres -v ON_ERROR_STOP=1 -At -F '|')
observed="$("${psql[@]}" -c "select current_setting('server_version_num')::int / 10000, current_setting('listen_addresses'), current_setting('data_directory'), current_setting('unix_socket_directories')")"
if [[ "$observed" != "$major||$data|$socket" ]]; then
  echo "Unexpected PostgreSQL fixture version or identity" >&2
  exit 1
fi
echo "Verified private socket PostgreSQL $major fixture"

# Only these exact live tests see the fixture. Broad Go matrix tests keep
# their existing behavior; do not activate other opt-in database suites.
export POSTGRES_TEST_URL="postgres://workflow_pg_ci@localhost/postgres?host=$socket&port=5432&sslmode=disable"
GOWORK=off go test -race -count=1 -mod=readonly -json ./pkg/postgreslock ./module ./store \
  -run '^(TestOwnedSessionLive|TestSharedNativeSessionLive|TestCanceledOperationWaitersLive|TestPostgresIaCStateStore_OwnedSessionLive|TestCleanupPending_PostgresLifecycleLiveRoundTrip|TestTenantScopedStatementIsolationPostgres|TestMigratorOwnedSessionLive|TestMigratorCanceledWaiterLive|TestMigratorLostUnlockLive|TestMigratorInterruptedUnlockLive|TestMigratorRollbackReceiptLive|TestMigratorConcurrentContendersLive)$' \
  -timeout=5m | tee "$result"
verify_receipt "$result"
leaks="$("${psql[@]}" -c "select (select count(*) from pg_locks where locktype='advisory'), (select count(*) from pg_stat_activity where state like 'idle in transaction%')")"
if [[ "$leaks" != '0|0' ]]; then
  echo "PostgreSQL race suite left advisory locks or idle transactions: $leaks" >&2
  exit 1
fi
echo "All twelve named PostgreSQL race tests passed without skips; zero leaked advisory locks or idle transactions."
