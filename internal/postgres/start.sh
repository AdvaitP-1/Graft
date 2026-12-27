umask 077
credentials=/run/graft/credentials
work=/run/graft/work
cd "${PGDATA:?}" || exit 1

reject() {
    echo "graft: $1" >&2
    exit 1
}

[ "$(cat PG_VERSION)" = 18 ] || reject "expected PostgreSQL 18 data"
if [ ! -d pg_wal ] || [ -L pg_wal ]; then reject "expected local WAL"; fi
[ -z "$(ls -A pg_tblspc)" ] || reject "external tablespaces are unsupported"
if [ -e standby.signal ] || [ -e recovery.signal ]; then reject "recovery configuration is unsupported"; fi
[ -z "$(sed '/^[[:space:]]*#/d; /^[[:space:]]*$/d' postgresql.auto.conf)" ] || reject "ALTER SYSTEM settings are unsupported"

# A Kubernetes fsGroup can make PGDATA group writable.
chmod 0700 .
: > "$work/postgresql.conf"
cat "$credentials/tls.key" > "$work/server.key"
chmod 0600 "$work/server.key"

if [ ! -e .graft-ready ]; then
    if [ ! -e .graft-pending ]; then
        LC_ALL=C pg_controldata | grep -Eq '^Database cluster state:[[:space:]]+shut down$' || reject "source must be cleanly stopped"
        # PostgreSQL does not flush this identity file with its WAL.
        cp -f "$credentials/ca.crt" .graft-new
        sync .graft-new
        mv .graft-new .graft-pending
    fi
    cmp -s .graft-pending "$credentials/ca.crt" || reject "wrong branch identity"
    sync .

    echo 'local postgres postgres peer' > "$work/pg_hba.conf"
    pg_ctl -w -t 30 -o "-c config_file=$work/postgresql.conf -c hba_file=$work/pg_hba.conf -c listen_addresses= -k $work" start
    trap 'pg_ctl -w -m fast stop' EXIT
    psql -Xqw -h "$work" -U postgres -d postgres -v ON_ERROR_STOP=1 <<'SQL'
BEGIN;
SET LOCAL search_path = pg_catalog;
SET LOCAL password_encryption = 'scram-sha-256';
DO $bootstrap$
DECLARE
    identity text := pg_read_file('.graft-pending');
BEGIN
    IF EXISTS (SELECT FROM pg_roles WHERE rolcanlogin AND rolname NOT IN ('postgres', 'graft')) THEN
        RAISE EXCEPTION 'unexpected login role in synthetic fixture';
    END IF;
    -- A prior attempt may have committed just before the container stopped.
    IF EXISTS (SELECT FROM pg_roles WHERE rolname = 'graft') THEN
        IF shobj_description('graft'::regrole, 'pg_authid') IS DISTINCT FROM identity THEN
            RAISE EXCEPTION 'unexpected graft role in source';
        END IF;
        RETURN;
    END IF;
    IF (SELECT array_agg(id) FROM public.graft_marker) IS DISTINCT FROM ARRAY[1] THEN
        RAISE EXCEPTION 'invalid synthetic fixture marker';
    END IF;

    CREATE ROLE graft LOGIN;
    EXECUTE format('COMMENT ON ROLE graft IS %L', identity);
    ALTER ROLE postgres PASSWORD NULL;
    REVOKE ALL ON DATABASE postgres FROM PUBLIC;
    GRANT CONNECT ON DATABASE postgres TO graft;
    GRANT USAGE, CREATE ON SCHEMA public TO graft;
    GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO graft;
    GRANT USAGE ON ALL SEQUENCES IN SCHEMA public TO graft;
    REVOKE INSERT, UPDATE, DELETE ON public.graft_marker FROM graft;
    ALTER TABLE IF EXISTS public.preferences OWNER TO graft;

    BEGIN
        EXECUTE format('ALTER ROLE graft PASSWORD %L', pg_read_file('/run/graft/credentials/password'));
    EXCEPTION WHEN OTHERS THEN
        RAISE EXCEPTION 'could not provision branch password';
    END;
END
$bootstrap$;
COMMIT;
SQL
    pg_ctl -w -m fast stop
    trap - EXIT
    mv .graft-pending .graft-ready
fi
cmp -s .graft-ready "$credentials/ca.crt" || reject "wrong branch identity"
sync .

echo 'hostssl postgres graft all scram-sha-256' > "$work/pg_hba.conf"
exec postgres -c config_file="$work/postgresql.conf" -c hba_file="$work/pg_hba.conf" \
    -c listen_addresses='*' -c unix_socket_directories='' -c ssl=on \
    -c ssl_cert_file="$credentials/tls.crt" -c ssl_key_file="$work/server.key"
