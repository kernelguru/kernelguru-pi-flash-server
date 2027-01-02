#!/bin/bash
# The whole way in an emulated ARM computer: boot files over TFTP, choose the SSD in the API, write, check, restart.
# The emulator has no Pi hardware, so this uses Debian's kernel. A second start checks Raspberry Pi's kernel with our init.
set -euo pipefail
cd "$(dirname "$0")/.."
work="$(mktemp -d)"; base=http://127.0.0.1:8090
export GUI_PASSWORD='Test $1 "x"' IMAGE_DIR="$work/extra" NO_PULL=1
mkdir -p "$IMAGE_DIR"

head -c 30000000 /dev/urandom > "$work/raw"; truncate -s 300M "$work/raw"; head -c 5000000 /dev/urandom >> "$work/raw"
truncate -s %512 "$work/raw"
gzip -1c "$work/raw" > "$IMAGE_DIR/gross.img.gz"; xz -0 -T0 -c "$work/raw" > "$IMAGE_DIR/klein.img.xz"
head -c 3000000 "$IMAGE_DIR/gross.img.gz" > "$IMAGE_DIR/kaputt.img.gz"
python3 -m http.server 8090 >/dev/null 2>&1 & other=$!; sleep 1
if bash setup.sh; then echo "belegter Port nicht bemerkt"; exit 1; fi
WEB_PORT=8095 bash setup.sh; curl -fsS http://127.0.0.1:8095/ | grep -q Pi-Flash-Server
kill $other; wait $other 2>/dev/null || true
bash setup.sh; curl -fsS http://127.0.0.1:8095/ | grep -q Pi-Flash-Server   # remembered
WEB_PORT=8090 bash setup.sh

# Debian's kernel and the drivers for the emulator's network card and SSD
docker run --rm -v "$work:/w" debian:trixie bash -ec 'dpkg --add-architecture arm64; apt-get update -qq
  p=$(apt-cache depends linux-image-cloud-arm64:arm64 | sed -n "s/.*Depends: \(linux-image-[0-9][^ ]*\).*/\1/p" | head -1)
  cd /tmp; apt-get download -qq "$p"; dpkg-deb -x linux-image*.deb /w/deb; chmod -R a+rwX /w'
mods=(); mkdir "$work/mod"
for m in failover net_failover virtio_net nvme-core nvme nvme-auth nvme-common virtio_pci virtio_pci_modern_dev virtio_pci_legacy_dev virtio virtio_ring hkdf; do
  f="$(find "$work/deb" -name "$m.ko*" | head -1)"; [ -n "$f" ] || continue
  case "$f" in *.xz) xz -dc "$f" > "$work/mod/$m.ko" ;; *) cp "$f" "$work/mod/$m.ko" ;; esac
  mods+=("$work/mod/$m.ko")
done
docker cp pi-flash-server:/boot "$work/pi"
CGO_ENABLED=0 GOARCH=arm64 go build -o "$work/agent" ./agent
docker create --name bb --platform linux/arm64 busybox:musl >/dev/null; docker cp bb:/bin/busybox "$work/busybox"; docker rm bb >/dev/null
cp -r "$work/pi" "$work/test"; ./build-boot.sh "$work/agent" "$work/busybox" "$work/test" "${mods[@]}" >/dev/null

api() { curl -fsS -b "$work/jar" -c "$work/jar" -H 'X-Flash: 1' "$@"; }
job() { api "$base/api/state" | jq -r ".job.$1"; }
phase() { # wait for one of the phases
  for _ in $(seq "$1"); do p="$(job phase)"; case " $2 " in *" $p "*) echo "Phase: $p"; return ;; esac; sleep 1; done
  echo "wartete auf $2, ist $p: $(job error)"; tail -c 3000 "$work/serial" | tr -d '\r'; exit 1
}
jq -n --arg p "$GUI_PASSWORD" '{Password:$p}' | api -d @- "$base/api/login" >/dev/null

if curl -fsS -m 5 "tftp://127.0.0.1/kernel_2712.img" -o /dev/null; then echo "TFTP ohne Auftrag"; exit 1; fi
boot() { # disk file: starts the emulator with an open job
  for f in config.txt initramfs.gz kernel_2712.img; do curl -fsS "tftp://127.0.0.1/1a2b3c4d/$f" -o "$work/got"; cmp "$work/got" "$work/pi/$f"; done
  line="$(curl -fsS "tftp://127.0.0.1/1a2b3c4d/cmdline.txt")"
  line="${line/ttyAMA10,115200/ttyAMA0}"; line="${line/127.0.0.1/10.0.2.2}"; line="${line/console=tty1/}"
  : > "$work/serial"
  timeout 900 qemu-system-aarch64 -M virt -cpu cortex-a76 -smp 4 -m 1024 -display none -monitor none -no-reboot \
    -serial "file:$work/serial" -kernel "$(echo "$work"/deb/boot/vmlinuz-*)" -initrd "$work/test/initramfs.gz" -append "$line" \
    -netdev user,id=n,hostfwd=tcp:127.0.0.1:2222-:22 -device virtio-net-pci,netdev=n,romfile= \
    -drive "file=$1,format=raw,if=none,id=d" -device nvme,drive=d,serial=test-ssd </dev/null & vm=$!
  phase 240 "${ready:-ready}"
  if [ -n "${ready:-}" ]; then job secret > "$work/secret"; return; fi
  disk="$(api "$base/api/state" | jq -c '.job.disks[0]')"; echo "$disk"
  [ "$(jq -r .name <<<"$disk")" = nvme0n1 ]
}
finished() { # after a job that worked
  wait $vm   # the restart ends the emulator
  if curl -fsS -m 5 "tftp://127.0.0.1/config.txt" -o /dev/null 2>&1; then echo "bootet nach dem Auftrag wieder von hier"; exit 1; fi
}
run() { # image, expected last phase
  echo "== $1 -> $2"
  api -d "{\"ID\":\"1/$1\"}" "$base/api/arm" >/dev/null
  head -c 700M /dev/zero | tr '\0' '\252' > "$work/ssd"   # something else was on it
  boot "$work/ssd"
  api -d "$(jq -c ".after=true" <<<"$disk")" "$base/api/start" >/dev/null
  phase 600 "$2"
  if [ "$2" = done ]; then
    finished
    job note | grep "Startlaufwerk"   # the emulator has no Pi firmware to tell, but the image is written all the same
    cmp "$work/raw" <(head -c "$(stat -c %s "$work/raw")" "$work/ssd")
    [ "$(tail -c 1M "$work/ssd" | tr -d '\0' | wc -c)" = 0 ]
  else
    job error; api -d '{}' "$base/api/cancel" >/dev/null; wait $vm
  fi
}
run gross.img.gz done
run klein.img.xz done
run kaputt.img.gz error

echo "== Backup"
truncate -s 2G "$work/voll"; sgdisk -n1:2048:+64M -n2:0:+200M -c2:daten "$work/voll" >/dev/null
dd if="$work/raw" of="$work/voll" bs=1M seek=70 count=150 conv=notrunc status=none
sha256sum "$work/voll" > "$work/voll.sum"
api -d '{}' "$base/api/backup" >/dev/null
boot "$work/voll"
api -d "$(jq -c '.file="Mein Backup"' <<<"$disk")" "$base/api/start" >/dev/null
phase 600 done; finished
sha256sum -c "$work/voll.sum"   # nothing was written to it
api "$base/api/download/0/Mein%20Backup.img.gz" -o "$work/backup.gz"
gzip -dc "$work/backup.gz" > "$work/backup"; ls -l "$work/backup.gz" "$work/backup"
sgdisk -v "$work/backup" | tee "$work/check"; grep -q "No problems found" "$work/check"

echo "== Backup auf ein kleineres Laufwerk"
api -d '{"ID":"0/Mein Backup.img.gz"}' "$base/api/arm" >/dev/null
truncate -s 400M "$work/klein"; boot "$work/klein"
api -d "$disk" "$base/api/start" >/dev/null
phase 600 done; finished
for n in 1 2; do
  read -r from to < <(sgdisk -i $n "$work/voll" | awk '/^First/{a=$3}/^Last/{print a, $3}')
  cmp <(dd if="$work/voll" bs=512 skip="$from" count=$((to-from+1)) status=none) <(dd if="$work/klein" bs=512 skip="$from" count=$((to-from+1)) status=none)
done

echo "== Backup abbrechen"
api -d '{}' "$base/api/backup" >/dev/null
boot "$work/ssd"
api -d "$(jq -c '.file="halb"' <<<"$disk")" "$base/api/start" >/dev/null
phase 60 "reading done"; api -d '{}' "$base/api/cancel" >/dev/null; wait $vm
if [ "$p" = reading ]; then sleep 2; [ -z "$(docker exec pi-flash-server ls -A /data/images | grep -v '^Mein Backup' || true)" ]; fi

echo "== Startlaufwerk auslesen, einmal anders: ohne Pi-Firmware eine klare Meldung"
truncate -s 1G "$work/start"; sgdisk -n1:2048:+300M -t1:0700 -n2:0:0 "$work/start" >/dev/null
mkfs.vfat -F 32 --offset 2048 "$work/start" 307200 >/dev/null; echo "# x" > "$work/c"; mcopy -i "$work/start@@1M" "$work/c" ::config.txt
sha256sum "$work/start" > "$work/start.sum"
api -d '{}' "$base/api/read" >/dev/null
boot "$work/start"; [ "$(jq -r .start <<<"$disk")" = true ]
api "$base/api/state" | jq -c .last
api -d '{"Drive":"usb"}' "$base/api/boot" >/dev/null
phase 60 failed; job error; finished
sha256sum -c "$work/start.sum"   # nothing was written to it

echo "== Startlaufwerk, dauerhaft: Pi aus Skript, Dateien wie von Raspberry Pis Werkzeugen"
pi() { # id, settings
  token="$(curl -fsS "tftp://127.0.0.1/1a2b3c4d/cmdline.txt" | sed 's/.*flash.token=//')"
  jq -n --arg id "$1" --arg c "$2" '{disks:[],boot:{id:$id,pi5:true,built:1750000000,config:$c}}' \
    | curl -fsS -H "X-Flash-Token: $token" -d @- "$base/agent/poll"
}
api -d '{}' "$base/api/read" >/dev/null
pi eins $'[all]\nBOOT_UART=1\nBOOT_ORDER=0xf4612\nTFTP_IP=1.2.3.4\n' | grep wait
[ "$(api "$base/api/state" | jq -r .last.order)" = 0xf4612 ]
api -d '{"Drive":"nvme","Always":true}' "$base/api/boot" >/dev/null
if curl -fsS -m 5 "tftp://127.0.0.1/1a2b3c4d/pieeprom.upd" -o /dev/null; then echo "Bootloader ohne Bestätigung"; exit 1; fi
job config > "$work/conf"; cat "$work/conf"
api -d '{"Order":"0xf4162"}' "$base/api/confirm" >/dev/null
for f in pieeprom.sig pieeprom.upd; do curl -fsS "tftp://127.0.0.1/1a2b3c4d/$f" -o "$work/$f"; done
python3 "$RPI_EEPROM/rpi-eeprom-config" "$work/pieeprom.upd" | tee "$work/now"; grep -qx "BOOT_ORDER=0xf4162" "$work/now"; grep -qx "TFTP_IP=1.2.3.4" "$work/now"
[ "$(head -1 "$work/pieeprom.sig")" = "$(sha256sum < "$work/pieeprom.upd" | cut -d' ' -f1)" ]
pi zwei "$(cat "$work/now")" | grep reboot; phase 5 done

echo "== Kernel des Pi 5 mit unserem Mini-Linux"
timeout -k 2 60 qemu-system-aarch64 -M virt,gic-version=2 -cpu cortex-a76 -m 1024 -display none -monitor none -serial "file:$work/pi5" \
  -kernel "$work/pi/kernel_2712.img" -initrd "$work/pi/initramfs.gz" -append "console=ttyAMA0 flash.url=http://10.0.2.2 flash.token=x" </dev/null || true
grep -m1 "Mini-Linux gestartet" "$work/pi5"

echo "== Rettungssystem mit dem Kernel des Pi 5"
test/rescue-pi.sh "$work/pi" "$work/busybox"

echo "== Rettungssystem benutzen"
# the emulator's kernel needs its own drivers
depmod -b "$work/deb/usr" "$(ls "$work/deb/usr/lib/modules")"; lib="$(echo "$work"/deb/usr/lib/modules/*)"; mkdir -p "$work/more/lib/rescue"
for m in fuse btrfs exfat ntfs3 ext4 vfat xfs nls_cp437 nls_ascii nls_iso8859-1 nls_utf8 crc32c crc32c_generic crc32c-cryptoapi xxhash_generic blake2b_generic; do
  sed -n "s|:||; \|/$m\.ko|{s| |\n|g;p}" "$lib/modules.dep" | grep . || true
done | sort -u | while read -r f; do
  n="$(basename "$f")"
  case "$f" in *.xz) xz -dc "$lib/$f" > "$work/more/lib/rescue/${n%.xz}" ;; *) cp "$lib/$f" "$work/more/lib/rescue/$n" ;; esac
done
gzip -dc "$work/pi/rescue.tar.gz" > "$work/rescue.tar"; tar -rf "$work/rescue.tar" -C "$work/more" ./lib; gzip -1 "$work/rescue.tar"
docker cp "$work/rescue.tar.gz" pi-flash-server:/boot/rescue.tar.gz
test/rescue-disk.sh "$work/krank" "$work/busybox"
api -d '{}' "$base/api/rescue" >/dev/null
ready=running boot "$work/krank"
test/rescue.sh 2222 "$(job secret)"
bash setup.sh >/dev/null   # a restart of the server must not end it
sleep 5; kill -0 $vm
sshpass -p "$(cat "$work/secret")" ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -p 2222 root@127.0.0.1 reboot || true
wait $vm
mcopy -n -i "$work/krank@@1M" ::config.txt - >/dev/null
n3="$(sgdisk -i 3 "$work/krank" | awk '/^First/{print $3}')"; dd if="$work/krank" of="$work/ntfs" bs=512 skip="$n3" count=262144 status=none
ntfscat "$work/ntfs" zuletzt.txt | grep zuletzt; ntfsfix -n "$work/ntfs"
n2="$(sgdisk -i 2 "$work/krank" | awk '/^First/{print $3}')"; dd if="$work/krank" of="$work/ext4" bs=512 skip="$n2" count=262144 status=none
e2fsck -fn "$work/ext4"; debugfs -R "cat /root/zuletzt" "$work/ext4" 2>/dev/null | grep zuletzt
bash setup.sh stop
echo "Test bestanden"
