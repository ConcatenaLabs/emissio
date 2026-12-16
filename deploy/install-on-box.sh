#!/bin/bash
# One-shot Emissio install for the sequentiatestnet.com box.
# Run as root: bash /root/sequentia/emissio/deploy/install-on-box.sh
set -euo pipefail

cd /root/sequentia/emissio

echo "== build =="
PATH=/root/toolchains/go/bin:$PATH go build .

echo "== user and files =="
# Emissio runs as its own system user, which owns its data and nothing else.
id emissio >/dev/null 2>&1 || useradd --system --user-group --home-dir /var/lib/emissio --shell /usr/sbin/nologin emissio
install -d -m 755 /opt/emissio
install -d -o emissio -g emissio -m 700 /var/lib/emissio

echo "== guard-check =="
# The new build reads the live database, as the service's user, before
# anything is installed: rows that would keep it from starting stop the
# deploy here, with the old revision still running.
bash deploy/guard-check-before-install.sh emissio /var/lib/emissio/emissio.db emissio /opt/emissio

echo "== X account ids =="
# Stop the running service before backfill so nothing writes an id-less X row
# alongside it and there is no dual-writer WAL contention. Verified X rows
# without an id get it read from their posts now; rows that cannot be filled
# are listed for a reviewer to handle from the desk, and do not stop the
# deploy. If backfill or any step before the restart fails, the EXIT trap
# starts the previous unit again so emissio is never left stopped.
was_running=0
restarted=0
restore_emissio() {
    if [ "$was_running" -eq 1 ] && [ "$restarted" -eq 0 ]; then
        systemctl start emissio || true
    fi
}
if systemctl is-active --quiet emissio; then
    was_running=1
    trap restore_emissio EXIT
    systemctl stop emissio
fi
if ! bash deploy/backfill-x-ids-before-install.sh emissio /var/lib/emissio/emissio.db emissio /opt/emissio /etc/emissio/emissio.env; then
    if [ "$was_running" -eq 1 ]; then
        echo "backfill failed: restarting previous emissio service" >&2
    fi
    exit 1
fi

echo "== install =="
install -m 755 emissio /opt/emissio/emissio.new && mv -f /opt/emissio/emissio.new /opt/emissio/emissio
chown -R emissio:emissio /var/lib/emissio
find /var/lib/emissio -maxdepth 1 -type f -exec chmod 600 {} +
install -d -m 755 /etc/emissio
[ -e /etc/emissio/emissio.env ] || install -m 600 /dev/null /etc/emissio/emissio.env
chmod 600 /etc/emissio/emissio.env

echo "== systemd =="
cp deploy/emissio.service /etc/systemd/system/emissio.service
systemctl daemon-reload
systemctl enable emissio
systemctl restart emissio
restarted=1
sleep 2
systemctl --no-pager --lines=3 status emissio | head -6

echo "== caddy route =="
if ! grep -q "handle_path /emissio" /etc/caddy/Caddyfile; then
    cp /etc/caddy/Caddyfile "/etc/caddy/Caddyfile.bak.$(date +%s)"
    python3 - <<'EOF'
import re
p = "/etc/caddy/Caddyfile"
s = open(p).read()
route = """    redir /emissio /emissio/ permanent
    handle_path /emissio/* {
        reverse_proxy 127.0.0.1:8095
    }
    handle {
        reverse_proxy 127.0.0.1:8080
    }
"""
# Replace the bare catch-all inside the canonical site block.
new = s.replace("sequentiatestnet.com {\n    reverse_proxy 127.0.0.1:8080\n}",
                "sequentiatestnet.com {\n" + route + "}", 1)
if new == s:
    raise SystemExit("Caddyfile did not match the expected canonical block; edit it by hand.")
open(p, "w").write(new)
print("Caddyfile updated")
EOF
    caddy validate --config /etc/caddy/Caddyfile
    systemctl reload caddy
else
    echo "route already present"
fi

echo "== smoke =="
curl -s -o /dev/null -w "local: %{http_code}\n" http://127.0.0.1:8095/emissio/
curl -s -o /dev/null -w "public: %{http_code}\n" https://sequentiatestnet.com/emissio/

echo "== admin account =="
echo "Create the admin from your own machine so the password never lives on this server:"
echo "  openssl rand -hex 12   (keep it in a local password store)"
echo "  printf '%s\n' 'that-password' | ssh root@<box> 'runuser -u emissio -- env EMISSIO_DB=/var/lib/emissio/emissio.db /opt/emissio/emissio createadmin you@example.com'"

echo "== done: https://sequentiatestnet.com/emissio/ =="
