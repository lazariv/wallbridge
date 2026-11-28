#!/bin/sh
# install.sh - install or update wallbridge (Debian / Raspberry Pi OS with systemd).
#   sudo sh ./install.sh
# Run it in a folder holding: the binary (wallbridge or wallbridge-linux-<arch>), ems-switch,
# wallbridge.service, evcc-conflicts.conf, config.example.yaml; optionally config.yaml and secrets/
# with eebus-cert.pem, eebus-key.pem, mqtt-password. `make dist` builds such a folder.
#
# - config.yaml next to this script replaces /etc/wallbridge/config.yaml (the old one is kept with a
#   date suffix). Without it an existing config stays; a first install gets config.example.yaml.
# - Files in secrets/ go to /etc/wallbridge (root:wallbridge 640) and are shredded here.
# - It never switches between evcc and wallbridge; that is: sudo ems-switch bridge | evcc
# - A running wallbridge is restarted with the new version.
set -eu
[ "$(id -u)" -eq 0 ] || { echo "run it with sudo: sudo sh $0" >&2; exit 1; }
D=$(cd "$(dirname "$0")" && pwd)

BIN=""
for f in "$D/wallbridge" "$D"/wallbridge-linux-*; do
	if [ -f "$f" ]; then BIN=$f; break; fi
done
[ -n "$BIN" ] || { echo "no wallbridge binary in $D" >&2; exit 1; }

id wallbridge > /dev/null 2>&1 ||
	useradd --system --no-create-home --home-dir /var/lib/wallbridge --shell /usr/sbin/nologin wallbridge
# the user who ran sudo may read the event log in /var/lib/wallbridge (from the next login on)
if [ -n "${SUDO_USER:-}" ] && [ "$SUDO_USER" != root ]; then usermod -aG wallbridge "$SUDO_USER"; fi

install -m755 "$BIN" /usr/local/bin/wallbridge
install -m755 "$D/ems-switch" /usr/local/bin/ems-switch

install -d -m750 -g wallbridge /etc/wallbridge
if [ -f "$D/config.yaml" ]; then
	if [ -f /etc/wallbridge/config.yaml ] && ! cmp -s "$D/config.yaml" /etc/wallbridge/config.yaml; then
		cp -p /etc/wallbridge/config.yaml "/etc/wallbridge/config.yaml.$(date +%Y%m%d-%H%M%S)"
	fi
	install -m640 -g wallbridge "$D/config.yaml" /etc/wallbridge/config.yaml
elif [ ! -f /etc/wallbridge/config.yaml ]; then
	install -m640 -g wallbridge "$D/config.example.yaml" /etc/wallbridge/config.yaml
	echo "NOTE: /etc/wallbridge/config.yaml is the example: edit it (station_id, cards, MQTT) before starting"
fi
# secrets: copied once, then removed from this folder
for f in eebus-cert.pem eebus-key.pem mqtt-password; do
	if [ -f "$D/secrets/$f" ]; then
		install -m640 -g wallbridge "$D/secrets/$f" "/etc/wallbridge/$f"
		shred -u "$D/secrets/$f"
	fi
done
rmdir "$D/secrets" 2> /dev/null || true

if [ -f "$D/README.md" ]; then
	install -d /usr/local/share/doc/wallbridge
	install -m644 "$D/README.md" /usr/local/share/doc/wallbridge/README.md
fi
install -m644 "$D/wallbridge.service" /etc/systemd/system/wallbridge.service
# evcc and wallbridge exclude each other (harmless without evcc)
install -d /etc/systemd/system/evcc.service.d
install -m644 "$D/evcc-conflicts.conf" /etc/systemd/system/evcc.service.d/conflicts.conf
systemctl daemon-reload

echo "installed: wallbridge $(/usr/local/bin/wallbridge -version)"
ls -l /etc/wallbridge
if systemctl is-active --quiet wallbridge; then
	systemctl restart wallbridge
	echo "wallbridge restarted with the new version"
fi
/usr/local/bin/ems-switch
