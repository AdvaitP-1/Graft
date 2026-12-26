set -eu
umask 077
export PGHOST=/work PGUSER=postgres PGDATABASE=postgres
cd /work
if [ "$1" = build ]; then
    initdb --no-instructions --auth-local=peer --auth-host=reject --locale=C.UTF-8 > /dev/null
else
    chmod 0700 "$PGDATA"
    LC_ALL=C pg_controldata | grep -Eq '^Database cluster state:[[:space:]]+shut down$'
    if [ -f /checks/canary ]; then
        [ -s /checks/canary ]
        rc=0
        LC_ALL=C grep -rqaFf /checks/canary "$PGDATA" || rc=$?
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
    pg_amcheck --install-missing --database=postgres >/work/check.log 2>&1
fi
pg_ctl -w -m fast stop
trap - EXIT

if [ "$1" = verify ]; then
    /tools/graft-import --probe
fi
