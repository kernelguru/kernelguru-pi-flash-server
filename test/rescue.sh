#!/bin/bash
# Uses a running rescue system like a person would: rescue.sh PORT PASSWORD
set -euo pipefail
opt=(-o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR -o ConnectTimeout=20)
on() { sshpass -p "$pw" ssh "${opt[@]}" -p "$port" root@127.0.0.1 "$@"; }
port="$1"; pw=falsch-falsch
if on true 2>/dev/null; then echo "falsches Passwort geht"; exit 1; fi
pw="$2"; on 'uname -r; free -m | head -2; rettung'
[ -z "$(on 'findmnt -rn -o TARGET | grep ^/mnt || true')" ]
echo "-- Werkzeuge"
on 'for c in "ddrescue --version" "testdisk /version" "smartctl --version" "nvme version" "sgdisk --version" "parted --version" "rsync --version" \
  "nano --version" "tmux -V" "curl --version" "btrfs --version" "xfs_repair -V" "ssh -V" "lspci --version" "apk --version"; do $c >/tmp/o 2>&1 || { echo "FEHLT: $c"; cat /tmp/o; exit 1; }; done; date'
d=/dev/nvme0n1p
echo "-- ext4"
if on "rettung pruefen ${d}2"; then echo "Schaden nicht bemerkt"; exit 1; fi
on "rettung reparieren ${d}2 && rettung pruefen ${d}2"
on "mkfs.btrfs -q ${d}5 && rettung schreiben ${d}5 && echo Hallo > /mnt/nvme0n1p5/text.txt && rettung aus"
echo "-- FAT, exFAT, Btrfs, NTFS prüfen"
for n in 1 4 5 3; do on "rettung pruefen $d$n"; done
echo "-- nur lesen"
before="$(on "sha256sum ${d}2 ${d}3 ${d}5")"
on "rettung lesen ${d}3 && rettung lesen ${d}5 && rettung lesen ${d}2 && grep Hallo /mnt/nvme0n1p3/text.txt /mnt/nvme0n1p5/text.txt"
if on "touch /mnt/nvme0n1p3/x || touch /mnt/nvme0n1p2/x || touch /mnt/nvme0n1p5/x" 2>/dev/null; then echo "schreibt trotz lesen"; exit 1; fi
if on "rettung reparieren ${d}3"; then echo "repariert etwas Eingehängtes"; exit 1; fi
on "rettung aus"
[ "$before" = "$(on "sha256sum ${d}2 ${d}3 ${d}5")" ]
echo "-- NTFS schreiben"
on "rettung schreiben ${d}3 && echo neu > '/mnt/nvme0n1p3/Größe ü.txt' && rettung aus && rettung reparieren ${d}3 && rettung lesen ${d}3 && cat '/mnt/nvme0n1p3/Größe ü.txt' && rettung aus"
echo "-- exFAT schreiben, scp"
on "rettung schreiben ${d}4"; echo hin > /tmp/rescue-scp; sshpass -p "$pw" scp "${opt[@]}" -P "$port" /tmp/rescue-scp root@127.0.0.1:/mnt/nvme0n1p4/; on "cat /mnt/nvme0n1p4/rescue-scp; rettung aus"
echo "-- installiertes System"
on "printf 'ls /boot/firmware\nprintf \"neu12345\\\\nneu12345\\\\n\" | passwd root\nexit\n' | rettung system" | tee /tmp/rescue-system; grep -q config.txt /tmp/rescue-system; grep -q "ist /boot/firmware" /tmp/rescue-system
on "rettung lesen ${d}2; grep -v :alt: /mnt/nvme0n1p2/etc/shadow; rettung aus"
on "ntfsfix -d ${d}3 >/dev/null"   # repairing has marked it for a check by Windows, which would hide whether it is unmounted well
# left mounted on purpose: ending has to take care of it
on "rettung schreiben ${d}3 && echo zuletzt > /mnt/nvme0n1p3/zuletzt.txt; rettung schreiben ${d}2 && echo zuletzt > /mnt/nvme0n1p2/root/zuletzt"
echo "Rettungssystem in Ordnung"
