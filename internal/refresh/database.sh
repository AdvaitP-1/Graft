set -eu
umask 077
export PGHOST=/work PGUSER=postgres PGDATABASE=postgres
cd /work
if [ "$1" = build ]; then
    initdb --no-instructions --auth-local=peer --auth-host=reject --locale=C.UTF-8 > /dev/null
else
    chmod 0700 "$PGDATA"
    LC_ALL=C pg_controldata | grep -Eq '^Database cluster state:[[:space:]]+shut down$'
    if [ "${2:-}" = checks ]; then
        cp /checks/canary /work/canary
        LC_ALL=C awk '
            NR > 64 || length > 256 || !/^[A-Za-z0-9_.-]+$/ { exit 1 }
            END { if (!NR) exit 1 }
        ' /work/canary
        rc=0
        LC_ALL=C grep -rqaFf /work/canary "$PGDATA" || rc=$?
        [ "$rc" = 1 ] || exit 1
    fi
fi

pg_ctl -l /work/server.log -o "-c listen_addresses= -k /work -c log_min_error_statement=panic" -w start
trap 'pg_ctl -w -m fast stop' EXIT
if [ "$1" = build ]; then
    /tools/graft-import
    psql -Xqw -v ON_ERROR_STOP=1 -c CHECKPOINT
else
    result=$(psql -XqAtw -v ON_ERROR_STOP=1 <<'SQL'
SELECT (SELECT array_agg(id) FROM public.graft_marker) = ARRAY[1]
    AND NOT EXISTS (SELECT FROM pg_roles WHERE rolcanlogin AND rolname <> 'postgres')
    AND NOT EXISTS (SELECT FROM pg_constraint WHERE NOT convalidated);
SQL
)
    [ "$result" = t ]
    if [ "${2:-}" = checks ]; then
        # A raw file scan can miss compressed values in TOAST storage.
        psql -Xqw -v ON_ERROR_STOP=1 >/work/canary.log 2>&1 <<'SQL'
DO $scan$
DECLARE
    markers text[] := string_to_array(rtrim(pg_read_file('/work/canary'), E'\n'), E'\n');
    relation regclass;
    found_marker boolean;
BEGIN
    FOR relation IN
        SELECT oid FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relkind = 'r'
    LOOP
        EXECUTE format(
            'SELECT EXISTS (SELECT FROM %s AS r WHERE EXISTS
                (SELECT FROM unnest($1) AS marker WHERE strpos(row_to_json(r)::text, marker) > 0))',
            relation)
        INTO found_marker USING markers;
        IF found_marker THEN
            RAISE EXCEPTION 'canary detected';
        END IF;
    END LOOP;
END
$scan$;
SQL
    fi
    pg_amcheck --install-missing --database=postgres >/work/check.log 2>&1
fi
pg_ctl -w -m fast stop
trap - EXIT

if [ "$1" = verify ]; then
    /tools/graft-import --probe
fi
