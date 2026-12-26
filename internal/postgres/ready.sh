credentials=/run/graft/credentials
PGHOST=$(cat "$credentials/host")
PGPASSWORD=$(cat "$credentials/password")
export PGHOST PGPASSWORD PGHOSTADDR=127.0.0.1 PGCONNECT_TIMEOUT=2
export PGSSLMODE=verify-full PGSSLROOTCERT="$credentials/ca.crt" PGREQUIREAUTH=scram-sha-256
marker=$(psql -XqAtw -U graft -d postgres -c 'SELECT id FROM public.graft_marker')
[ "$marker" = 1 ]
