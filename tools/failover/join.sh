#!/usr/bin/env bash
set -euo pipefail
[[ $(hostname) == lima-graft-m0-ha-*-agent && ! -e /etc/rancher && ${1:-} =~ ^[0-9.]+$ ]] || exit 1

install -m 0600 /dev/stdin /etc/graft-agent-token
test -s /etc/graft-agent-token
echo iscsi_tcp >/etc/modules-load.d/graft-iscsi.conf
cat >/etc/systemd/system/k3s-agent.service <<EOF
[Unit]
Wants=network-online.target
After=network-online.target iscsid.service
[Service]
ExecStart=/usr/local/bin/k3s agent --server https://$1:6443 --token-file /etc/graft-agent-token
Restart=always
RestartSec=5
Delegate=yes
KillMode=process
[Install]
WantedBy=multi-user.target
EOF
systemctl enable --now k3s-agent
