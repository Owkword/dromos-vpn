#!/usr/bin/env bash
set -euo pipefail

# One-command deploy script for Oracle Cloud Always Free (Ubuntu 22.04/24.04) or any Linux VPS.
# Runs Dromos Blind UDP-500/4500 Relay + automatic HTTPS (Caddy) on port 443 for /knock.
# Usage: sudo bash deploy_oracle_free.sh relay.yourdomain.com

DOMAIN="${1:-}"
if [ -z "$DOMAIN" ]; then
  echo "Usage: sudo bash deploy_oracle_free.sh <relay-domain-or-sslip.io>"
  echo "Example: sudo bash deploy_oracle_free.sh 1.2.3.4.sslip.io"
  exit 1
fi

apt-get update
apt-get install -y golang-go caddy ufw

mkdir -p /opt/dromos-relay
cp main.go go.mod /opt/dromos-relay/
cd /opt/dromos-relay
go build -ldflags="-s -w" -o /usr/local/bin/dromos-relay .

cat >/etc/systemd/system/dromos-relay.service <<'EOF'
[Unit]
Description=Dromos Blind IKEv2/ESP UDP-4500 Relay
After=network-online.target

[Service]
ExecStart=/usr/local/bin/dromos-relay -http 127.0.0.1:8080 -udp500 :500 -udp4500 :4500
Restart=always
RestartSec=2

[Install]
WantedBy=multi-user.target
EOF

cat >/etc/caddy/Caddyfile <<EOF
${DOMAIN} {
    reverse_proxy 127.0.0.1:8080
}
EOF

# Open firewall (also open UDP 500, UDP 4500, TCP 80, TCP 443 in Oracle Cloud Security List!)
ufw allow 22/tcp || true
ufw allow 80/tcp || true
ufw allow 443/tcp || true
ufw allow 500/udp || true
ufw allow 4500/udp || true

systemctl daemon-reload
systemctl enable --now dromos-relay caddy
echo "Dromos Blind Relay is LIVE on https://${DOMAIN} (UDP 500 & 4500)!"
