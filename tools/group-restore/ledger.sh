#!/usr/bin/env bash
set -euo pipefail
export PGHOST=/tmp PGDATA=/data/db LC_ALL=C

if [[ $1 == source ]]; then
    initdb --waldir=/wal/log --auth-local=trust --auth-host=reject --data-checksums
elif [[ $1 == restored ]]; then
    pg_controldata | grep -E '^Database cluster state: +in production$' >/dev/null
    # A running source leaves its PID in the private copy.
    rm "$PGDATA/postmaster.pid"
else
    exit 2
fi

chmod 0700 "$PGDATA"
[[ $(readlink "$PGDATA/pg_wal") == /wal/log ]]
pg_ctl -w -o "-k /tmp -c listen_addresses=''" start
trap 'pg_ctl -w -m fast stop' EXIT

if [[ $1 == source ]]; then
    psql -Xq -v ON_ERROR_STOP=1 <<'SQL' >/dev/null
CREATE TABLE accounts (id int PRIMARY KEY, balance int NOT NULL CHECK (balance >= 0));
INSERT INTO accounts VALUES (1, 1000000), (2, 1000000);
CREATE TABLE ledger (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    debit int NOT NULL REFERENCES accounts,
    credit int NOT NULL REFERENCES accounts
);
CREATE FUNCTION transfer() RETURNS void LANGUAGE sql AS $$
    UPDATE accounts SET balance = balance - 1 WHERE id = 1;
    UPDATE accounts SET balance = balance + 1 WHERE id = 2;
    INSERT INTO ledger (debit, credit) VALUES (1, 2);
$$;
CREATE TABLE marker (id int PRIMARY KEY);
CHECKPOINT;
INSERT INTO marker VALUES (123);
SELECT transfer();
\! touch /tmp/ready
SELECT transfer()
\watch 0.02
SQL
    exit 1
fi

recovered=$(psql -XAt -v ON_ERROR_STOP=1 <<'SQL'
SELECT count(*) FROM ledger
HAVING count(*) = max(id) AND min(id) = 1
   AND bool_and(debit = 1 AND credit = 2)
   AND (SELECT count(*) FROM accounts) = 2
   AND (SELECT balance FROM accounts WHERE id = 1) = 1000000 - count(*)
   AND (SELECT balance FROM accounts WHERE id = 2) = 1000000 + count(*)
   AND EXISTS (SELECT 1 FROM marker WHERE id = 123);
SQL
)
[[ -n $recovered ]] || { echo "Inconsistent recovered ledger" >&2; exit 1; }
pg_amcheck --install-missing --database=postgres
psql -X -v ON_ERROR_STOP=1 -c 'CREATE TABLE clone_only (id int)'
echo "Recovered $recovered transfers"
printf '%s' "$recovered" > /dev/termination-log
