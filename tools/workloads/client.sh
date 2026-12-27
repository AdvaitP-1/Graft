#!/bin/sh
set -eu
PGHOST=$(cat /db/host)
PGDATABASE=$(cat /db/database)
PGUSER=$(cat /db/username)
PGPASSWORD=$(cat /db/password)
export PGHOST PGDATABASE PGUSER PGPASSWORD PGCONNECT_TIMEOUT=3
export PGSSLMODE=verify-full PGSSLROOTCERT=/db/ca.crt PGREQUIREAUTH=scram-sha-256
export PGOPTIONS='-c statement_timeout=60s'

query() {
    psql -XqAtw -v ON_ERROR_STOP=1 -v branch="$BRANCH_UID" "$@"
}

echo connection > /dev/termination-log
for attempt in 1 2 3 4 5; do
    if length=$(query -c "SELECT length(body) FROM public.payload WHERE id = $PAYLOAD_END"); then
        test "$length" = 1024
        break
    fi
    if [ "$attempt" = 5 ]; then exit 1; fi
    sleep 1
done
authenticated=$(date +%s%3N)

echo migration > /dev/termination-log
query <<'SQL'
BEGIN;
CREATE TABLE billing AS SELECT id, name, :'branch'::text AS owner FROM public.customers;
ALTER TABLE billing ALTER COLUMN id TYPE bigint;
UPDATE billing SET name = upper(name) WHERE id % 10 = 0;
CREATE UNIQUE INDEX billing_id ON billing (id);
COMMIT;
SQL
committed=$(date +%s%3N)

echo integrity > /dev/termination-log
verified=$(query <<'SQL'
SELECT count(*) = 100000 AND min(id) = 1 AND max(id) = 100000
    AND count(*) FILTER (WHERE name = 'CUSTOMER-' || id) = 10000
    AND bool_and(owner = :'branch')
FROM billing;
SQL
)
test "$verified" = t
echo "$authenticated $committed" > /dev/termination-log
