#!/bin/bash
# Installs or updates the radio site on an Ubuntu or Debian server.
# Usage: sudo bash setup.sh DOMAIN ["SITE NAME"]
# Without a domain, for a PC at home: sudo bash setup.sh home ["SITE NAME"]
# Run it with a domain later to put the same site online.
# Needs the radio_site program in the same folder. Safe to run again.
set -euo pipefail

fail() { echo "Stopped: $*" >&2; exit 1; }

domain=${1:-}
name=${2:-My Radio Site}
cd "$(dirname "$0")"

[ "$(id -u)" = 0 ] || fail "run this with sudo."
[ "$domain" = home ] || [[ $domain =~ ^[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)+$ ]] || fail "give your domain, like: sudo bash setup.sh radio.example.com \"My Radio\""
[[ $name != *[\"\\\$\`]* && $name != *$'\n'* ]] || fail "the site name can't contain quotes, backslashes, \$ or \`."
[ -f radio_site ] || fail "the radio_site program isn't in $PWD."
command -v apt-get >/dev/null || fail "this script is for Ubuntu and Debian."
chmod +x radio_site
# With wrong arguments the program prints how to use it. If it can't even do that, it was built for another kind of computer.
check=$(cd "$(mktemp -d)" && "$OLDPWD/radio_site" help 2>&1) || true
[[ $check == *usage:* ]] || fail "radio_site doesn't run here. This server is $(uname -m): build with GOARCH=arm64 for aarch64, or amd64 for x86_64."
if [ "$domain" != home ] && ! command -v caddy >/dev/null && ss -Hltn '( sport = :80 or sport = :443 )' | grep -q .; then
	fail "another web server already uses port 80 or 443. Set that one up instead, as the README describes."
fi

apt-get update -qq
if [ "$domain" = home ]; then
	host=
	packages=curl
else
	echo "Installing Caddy, which handles HTTPS"
	host=127.0.0.1 # only Caddy talks to the site directly
	packages="caddy curl"
fi
DEBIAN_FRONTEND=noninteractive apt-get install -y -qq $packages >/dev/null

echo "Installing the site"
id radio_site >/dev/null 2>&1 || useradd --system --home-dir /var/lib/radio_site --shell /usr/sbin/nologin radio_site
install -m 755 radio_site /usr/local/bin/radio_site.new
mv /usr/local/bin/radio_site.new /usr/local/bin/radio_site
if [ ! -f /etc/radio_site.env ]; then
	cat >/etc/radio_site.env <<EOF
# Settings for the radio site. After a change: sudo systemctl restart radio_site
SITE_NAME="$name"
HOST=$host
PORT=8000
LIVE_PORT=8005
MUSIC_MB=200
EOF
fi
sed -i "s/^HOST=.*/HOST=$host/" /etc/radio_site.env
cat >/etc/systemd/system/radio_site.service <<'EOF'
[Unit]
Description=Radio site
After=network-online.target
Wants=network-online.target

[Service]
User=radio_site
StateDirectory=radio_site
StateDirectoryMode=0755
WorkingDirectory=/var/lib/radio_site
EnvironmentFile=/etc/radio_site.env
ExecStart=/usr/local/bin/radio_site
Restart=always
RestartSec=2
LimitNOFILE=65536
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
PrivateDevices=yes

[Install]
WantedBy=multi-user.target
EOF

if [ "$domain" != home ]; then
	# Other sites on this server keep their own part of the Caddyfile.
	cat >/etc/caddy/radio_site.caddy <<EOF
$domain {
	reverse_proxy 127.0.0.1:8000
}
EOF
	touch /etc/caddy/Caddyfile
	if ! grep -qx 'import radio_site.caddy' /etc/caddy/Caddyfile; then
		printf '\nimport radio_site.caddy\n' >>/etc/caddy/Caddyfile
	fi
	caddy validate --config /etc/caddy/Caddyfile --adapter caddyfile >/dev/null 2>&1 ||
		fail "Caddy doesn't accept its settings. See: caddy validate --config /etc/caddy/Caddyfile --adapter caddyfile"
fi

if command -v ufw >/dev/null && ufw status | grep -q '^Status: active'; then
	echo "Opening the firewall"
	ports="80/tcp 443/tcp 8005/tcp"
	[ "$domain" != home ] || ports="8000/tcp 8005/tcp"
	for port in $ports; do ufw allow "$port" >/dev/null; done
fi

echo "Starting"
systemctl daemon-reload
systemctl enable --quiet radio_site
systemctl restart radio_site
if [ "$domain" = home ]; then
	# A PC that falls asleep takes the station off air.
	systemctl mask --quiet sleep.target suspend.target hibernate.target hybrid-sleep.target
else
	systemctl enable --quiet caddy
	systemctl reload-or-restart caddy
fi
for _ in $(seq 20); do
	if curl -fsS -o /dev/null http://127.0.0.1:8000/ 2>/dev/null; then
		echo
		if [ "$domain" = home ]; then
			echo "The site is running. On this PC: http://localhost:8000"
			echo "On other devices in your home: http://$(hostname -I | cut -d' ' -f1):8000"
			echo "This PC no longer goes to sleep by itself."
			exit 0
		fi
		echo "The site is running: https://$domain"
		echo "If it doesn't open, check that $domain points to this server, and that your"
		echo "hosting provider's firewall lets in ports 80, 443 and 8005."
		exit 0
	fi
	sleep 0.5
done
journalctl -u radio_site -n 20 --no-pager >&2 || true
fail "the site didn't start. The lines above say why."
