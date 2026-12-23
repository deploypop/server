#!/usr/bin/env bash
# Always create a private, disposable cluster. Never migrate the developer's DB.
set -euo pipefail
umask 077
if [[ -z "${PG_BIN:-}" ]]; then
  if [[ -x .local/pg/bin/postgres ]]; then
    PG_BIN="$PWD/.local/pg/bin"
  elif command -v pg_config >/dev/null; then
    PG_BIN=$(pg_config --bindir)
  else
    echo "Set PG_BIN to the PostgreSQL 16 bin directory." >&2
    exit 1
  fi
fi
"$PG_BIN/postgres" --version | grep -E 'PostgreSQL\) 16\.'
root=$(mktemp -d /tmp/deploypop-test.XXXXXXXX)
cleanup() {
  if [[ -e "$root/data/postmaster.pid" ]]; then
    "$PG_BIN/pg_ctl" -D "$root/data" -m fast -w stop
  fi
  rm -r -- "$root"
}
trap cleanup EXIT
"$PG_BIN/initdb" -U deploypop_test -D "$root/data" -A trust --no-locale --encoding=UTF8 >"$root/init.log"
"$PG_BIN/pg_ctl" -D "$root/data" -l "$root/db.log" -o "-c listen_addresses='' -k $root" -w start
if [[ ${1:-} == dev ]]; then
  export DEPLOYPOP_DATABASE_URL="postgres://deploypop_test@/postgres?sslmode=disable&host=$root"
  export DEPLOYPOP_LISTEN_ADDR=127.0.0.1:8080
  echo "Disposable development database. All data will be removed on exit."
  export DEPLOYPOP_DEV_MAIL_DIR="$root/mail"
  export DEPLOYPOP_SOURCE_DIR="$root/sources"
  mkdir -m700 "$DEPLOYPOP_DEV_MAIL_DIR" "$DEPLOYPOP_SOURCE_DIR"
  echo "Local inbox (no external email): $DEPLOYPOP_DEV_MAIL_DIR"
  bin/migrate
  bin/api
  exit 0
fi
export DEPLOYPOP_TEST_SOCKET="$root"
go test -race -count=1 -tags=integration -v ./internal/postgres
# Reuse the cluster, but create an empty database for the binary tests.
export PG_BIN
python3 scripts/smoke.py
