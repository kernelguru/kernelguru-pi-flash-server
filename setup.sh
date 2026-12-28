#!/bin/bash
# Pi-Flash-Server einrichten, starten oder aktualisieren.
#
#   sudo bash setup.sh              einrichten und starten
#   sudo bash setup.sh password     neues Passwort
#   sudo bash setup.sh stop         anhalten
#
# Einstellbar über Umgebungsvariablen:
#   WEB_PORT       Port der Weboberfläche                       (8090)
#   IMAGE_DIR      weiterer Ordner mit Images, wird nur gelesen (/opt/malum-linux-builder/data/out, falls vorhanden)
#   GUI_PASSWORD   Passwort ohne Rückfrage
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")"
image=ghcr.io/kernelguru/kernelguru-pi-flash-server:latest

die() { echo "Fehler: $*" >&2; exit 1; }
[ "$(id -u)" = 0 ] || die "bitte als root starten (sudo)"
docker compose version >/dev/null 2>&1 || die "docker compose fehlt"
# What is given now wins over what an earlier run saved in .env
given_port="${WEB_PORT:-}"; given_dir="${IMAGE_DIR:-}"
if [ -f .env ]; then . ./.env; fi
WEB_PORT="${given_port:-${WEB_PORT:-}}"; IMAGE_DIR="${given_dir:-${IMAGE_DIR:-}}"
WEB_PORT="${WEB_PORT:-8090}"
case "$WEB_PORT" in *[!0-9]*) die "WEB_PORT muss eine Zahl sein" ;; esac
malum=/opt/malum-linux-builder/data/out
[ -n "${IMAGE_DIR:-}" ] || { [ -d "$malum" ] && IMAGE_DIR="$malum" || IMAGE_DIR="$PWD/data/extra"; }

action="${1:-start}"
case "$action" in
  start|password) ;;
  stop) docker compose down; exit ;;
  *) die "unbekannter Befehl: $action" ;;
esac

mkdir -p data/images "$IMAGE_DIR"
chmod 700 data
printf 'WEB_PORT=%q\nIMAGE_DIR=%q\n' "$WEB_PORT" "$IMAGE_DIR" > .env
if [ -z "${NO_PULL:-}" ]; then
  docker compose pull -q || docker compose build --pull
fi

if [ "$action" = password ] || [ ! -s data/password ]; then
  password="${GUI_PASSWORD:-}"
  if [ -z "$password" ]; then
    read -rsp "Passwort für die Weboberfläche (mindestens 8 Zeichen): " password; echo
    read -rsp "Noch einmal: " again; echo
    [ "$password" = "$again" ] || die "die Passwörter sind verschieden"
  fi
  printf '%s\n' "$password" | docker run --rm -i -v "$PWD/data:/data" "$image" password || die "Passwort nicht gesetzt"
fi

docker compose down 2>/dev/null || true
used="$(ss -Hltnp "sport = :$WEB_PORT" 2>/dev/null || true)"
[ -z "$used" ] || die "Port $WEB_PORT ist schon belegt: $used
Anderen Port nehmen, zum Beispiel: WEB_PORT=8095 bash setup.sh"
used="$(ss -Hlunp "sport = :69" 2>/dev/null || true)"
[ -z "$used" ] || die "UDP-Port 69 (TFTP) ist schon belegt: $used"
docker compose up -d
for _ in $(seq 20); do
  curl -fs -o /dev/null "http://127.0.0.1:$WEB_PORT/" && break
  sleep 1
done
curl -fs -o /dev/null "http://127.0.0.1:$WEB_PORT/" || { docker compose logs --tail 20; die "Der Server startet nicht. Ist Port $WEB_PORT oder UDP 69 schon belegt?"; }

ip="$(ip -4 route get 1.1.1.1 2>/dev/null | sed -n 's/.* src \([0-9.]*\).*/\1/p' | head -1)"
url="http://${ip:-IP-DES-SERVERS}:$WEB_PORT"
cat <<EOF

Läuft: $url
Images liegen in $PWD/data/images und $IMAGE_DIR

Einmalig auf dem Pi 5 unter Raspberry Pi OS:
  curl -s $url/pi-setup.sh -o pi-setup.sh && sudo bash pi-setup.sh
EOF
