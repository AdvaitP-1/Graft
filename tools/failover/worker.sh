#!/usr/bin/env bash
set -euo pipefail
[[ $# -ge 4 && $PWD == /tmp/graft-lab && $1 == lima-graft-m0-ha-*-agent && $1 == "$(hostname)" ]]
[[ -f /etc/graft-agent-token && -f /etc/systemd/system/k3s-agent.service ]]
action=$2
if [[ $action == write ]]; then
    [[ $# == 5 && $3 =~ ^[a-f0-9]{64}$ && $4 =~ ^(api|replication)$ && $5 =~ ^[1-3]$ ]]
    # shellcheck disable=SC2016 # The worker reads credentials inside the original writer.
    k3s crictl exec "$3" sh -ec '
        PGHOST=$(cat /run/graft/credentials/host)
        PGPASSWORD=$(cat /run/graft/credentials/password)
        export PGHOST PGPASSWORD PGHOSTADDR=127.0.0.1 PGCONNECT_TIMEOUT=3
        export PGSSLMODE=verify-full PGSSLROOTCERT=/run/graft/credentials/ca.crt PGREQUIREAUTH=scram-sha-256
        exec psql -Xqw -U graft -d postgres -v ON_ERROR_STOP=1 -c "$1"
    ' sh "INSERT INTO witnesses VALUES ('$4', $5, (SELECT max(id) FROM probes))"
    exit
fi

[[ $# == 4 ]]
case $3 in
    api)
        [[ $4 =~ ^[0-9]+(\.[0-9]+){3}$ ]]
        grep -Fq -- "--server https://$4:6443 " /etc/systemd/system/k3s-agent.service
        rule=(OUTPUT -p tcp -d "$4" --dport 6443)
        ;;
    replication)
        [[ $4 =~ ^10\.42\.[0-9]+\.[0-9]+:[1-9][0-9]{3,4}$ ]]
        port=${4#*:}
        # Longhorn v1 replica control and data ports.
        rule=(FORWARD -p tcp -d "${4%:*}" --dport "$port:$((port + 1))")
        ;;
    *) exit 2 ;;
esac
rule+=(-m comment --comment graft-partition -j REJECT --reject-with tcp-reset)
case $action in
    cut)
        systemd-run --quiet --unit=graft-heal --on-active=210s iptables -w 5 -D "${rule[@]}"
        iptables -w 5 -I "${rule[@]}"
        ;;
    heal)
        iptables -w 5 -D "${rule[@]}"
        systemctl stop graft-heal.timer
        ;;
    *) exit 2 ;;
esac
