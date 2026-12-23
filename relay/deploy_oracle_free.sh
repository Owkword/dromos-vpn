#!/usr/bin/env bash
set -euo pipefail

# One-command deploy script for Oracle Cloud Always Free (Ubuntu 22.04/24.04) or any Linux VPS.
# Runs Dromos Blind UDP-500/4500 Relay + automatic HTTPS (Caddy) on port 443 for /knock.
# Usage:
#   curl -fsSL https://raw.githubusercontent.com/Owkword/dromos-vpn/main/relay/deploy_oracle_free.sh | sudo bash

DOMAIN="${1:-}"
if [ -z "$DOMAIN" ]; then
  PUB_IP="$(curl -4fsS https://api.ipify.org || curl -4fsS https://icanhazip.com)"
  PUB_IP="$(echo "$PUB_IP" | tr -d '[:space:]')"
  if [ -z "$PUB_IP" ]; then
    echo "Could not auto-detect public IPv4. Pass domain manually: sudo bash deploy_oracle_free.sh <domain>"
    exit 1
  fi
  DOMAIN="${PUB_IP}.nip.io"
fi

echo "==> Installing Go, Caddy, and curl for Dromos Relay (${DOMAIN})..."
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y -qq golang-go caddy curl

mkdir -p /opt/dromos-relay
curl -fsSL https://raw.githubusercontent.com/Owkword/dromos-vpn/main/relay/main.go -o /opt/dromos-relay/main.go
curl -fsSL https://raw.githubusercontent.com/Owkword/dromos-vpn/main/relay/go.mod -o /opt/dromos-relay/go.mod

cd /opt/dromos-relay
go build -ldflags="-s -w" -o /usr/local/bin/dromos-relay .

cat >/etc/systemd/system/dromos-relay.service <<'EOF'
[Unit]
Description=Dromos Blind IKEv2/ESP UDP-4500 Relay
After=network-online.target
Wants=network-online.target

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

# Open Oracle Cloud Ubuntu default iptables (insert at top before REJECT rules) + ufw if enabled
for rule in "-p tcp --dport 80" "-p tcp --dport 443" "-p udp --dport 500" "-p udp --dport 4500"; do
  iptables -C INPUT $rule -j ACCEPT 2>/dev/null || iptables -I INPUT 1 $rule -j ACCEPT
done
if [ -d /etc/iptables ]; then
  iptables-save >/etc/iptables/rules.v4 || true
fi
if command -v ufw >/dev/null 2>&1; then
  ufw allow 80/tcp || true
  ufw allow 443/tcp || true
  ufw allow 500/udp || true
  ufw allow 4500/udp || true
fi

systemctl daemon-reload
systemctl enable --now dromos-relay
systemctl restart dromos-relay caddy

echo ""
echo "=================================================================="
echo " DROMOS BLIND RELAY IS LIVE!"
echo " Relay Hostname: ${DOMAIN}"
echo " Health Check:   https://${DOMAIN}/health"
echo "=================================================================="
