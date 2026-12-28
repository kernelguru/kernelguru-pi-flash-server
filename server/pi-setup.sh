#!/bin/bash
# Stellt auf einem Raspberry Pi 5 (unter Raspberry Pi OS) den Start vom Pi-Flash-Server ein.
#   curl -s http://@SERVER@:8090/pi-setup.sh -o pi-setup.sh && sudo bash pi-setup.sh
# Rückgängig: sudo bash pi-setup.sh zurueck
set -euo pipefail
server="@SERVER@"
backup=/var/lib/pi-flash-eeprom.conf

[ "$(id -u)" = 0 ] || { echo "Bitte mit sudo starten."; exit 1; }
command -v rpi-eeprom-config >/dev/null || { echo "rpi-eeprom-config fehlt: sudo apt install rpi-eeprom"; exit 1; }
grep -qE "Raspberry Pi (5|500|Compute Module 5)" /proc/device-tree/model || { echo "Das ist kein Raspberry Pi 5."; exit 1; }

if [ "${1:-}" = zurueck ]; then
  [ -f "$backup" ] || { echo "Keine Sicherung gefunden ($backup)."; exit 1; }
  rpi-eeprom-config --apply "$backup"
  echo "Alte Einstellungen vorgemerkt. Jetzt neu starten: sudo reboot"
  exit
fi

[ -f "$backup" ] || rpi-eeprom-config > "$backup"
new="$(mktemp)"
rpi-eeprom-config | grep -vE '^(BOOT_ORDER|TFTP_IP|DHCP_TIMEOUT)=' > "$new"
grep -q '^\[all\]' "$new" || sed -i '1i [all]' "$new"
# read from the right: network, SD card, NVMe, USB, and again
printf '\n[all]\nBOOT_ORDER=0xf4612\nTFTP_IP=%s\nDHCP_TIMEOUT=10000\n' "$server" >> "$new"
echo "Neue Bootloader-Einstellungen:"
cat "$new"
read -rp "Übernehmen? [j/N] " ok </dev/tty
[ "$ok" = j ] || { echo "Nichts geändert."; exit 1; }
rpi-eeprom-config --apply "$new"
echo "Sicherung der alten Einstellungen: $backup"
echo "Fertig. Die Einstellung gilt nach dem nächsten Neustart: sudo reboot"
