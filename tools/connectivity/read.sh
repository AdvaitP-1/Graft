#!/bin/sh

# Run only the initial read here. A failed write may already have committed.
read_when_ready() {
    export LC_ALL=C
    attempt=0
    first=$(date +%s%3N)
    sent=$first
    for delay in 0.1 0.2 0.4 0.8 0; do
        attempt=$((attempt + 1))
        if result=$(psql -XqAtw -v ON_ERROR_STOP=1 -c "$1" 2>&1); then
            authenticated=$(date +%s%3N)
            return 0
        else
            status=$?
        fi
        case "$status:$result" in
            2:*"Connection refused"*|2:*"timeout expired"*) ;;
            *) break ;;
        esac
        if [ "$delay" = 0 ]; then break; fi
        sleep "$delay"
        sent=$(date +%s%3N)
    done
    echo "Database read failed after $attempt attempt(s)" >&2
    return 1
}
