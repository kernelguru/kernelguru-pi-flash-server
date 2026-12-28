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
run() { # image, expected last phase
  echo "== $1 -> $2"
  api -d "{\"ID\":\"1/$1\"}" "$base/api/arm" >/dev/null
  for f in config.txt initramfs.gz kernel_2712.img; do curl -fsS "tftp://127.0.0.1/1a2b3c4d/$f" -o "$work/got"; cmp "$work/got" "$work/pi/$f"; done
  line="$(curl -fsS "tftp://127.0.0.1/1a2b3c4d/cmdline.txt")"
  line="${line/ttyAMA10,115200/ttyAMA0}"; line="${line/127.0.0.1/10.0.2.2}"; line="${line/console=tty1/}"
  head -c 700M /dev/zero | tr '\0' '\252' > "$work/ssd"   # something else was on it
  : > "$work/serial"
  timeout 900 qemu-system-aarch64 -M virt -cpu cortex-a76 -smp 4 -m 1024 -display none -monitor none -no-reboot \
    -serial "file:$work/serial" -kernel "$(echo "$work"/deb/boot/vmlinuz-*)" -initrd "$work/test/initramfs.gz" -append "$line" \
    -netdev user,id=n -device virtio-net-pci,netdev=n,romfile= \
    -drive "file=$work/ssd,format=raw,if=none,id=d" -device nvme,drive=d,serial=test-ssd </dev/null & vm=$!
  phase 240 ready
  api "$base/api/state" | jq -c .job.disks
  disk="$(api "$base/api/state" | jq -c '.job.disks[0]')"
  [ "$(jq -r .name <<<"$disk")" = nvme0n1 ]
  api -d "$disk" "$base/api/start" >/dev/null
  phase 600 "$2"
  if [ "$2" = done ]; then
    wait $vm   # the restart ends the emulator
    cmp "$work/raw" <(head -c "$(stat -c %s "$work/raw")" "$work/ssd")
    [ "$(tail -c 1M "$work/ssd" | tr -d '\0' | wc -c)" = 0 ]
    if curl -fsS -m 5 "tftp://127.0.0.1/config.txt" -o /dev/null 2>&1; then echo "bootet nach dem Schreiben wieder von hier"; exit 1; fi
  else
    job error; api -d '{}' "$base/api/cancel" >/dev/null; wait $vm
  fi
}
run gross.img.gz done
run klein.img.xz done
run kaputt.img.gz error

echo "== Kernel des Pi 5 mit unserem Mini-Linux"
timeout -k 2 60 qemu-system-aarch64 -M virt,gic-version=2 -cpu cortex-a76 -m 1024 -display none -monitor none -serial "file:$work/pi5" \
  -kernel "$work/pi/kernel_2712.img" -initrd "$work/pi/initramfs.gz" -append "console=ttyAMA0 flash.url=http://10.0.2.2 flash.token=x" </dev/null || true
grep -m1 "Mini-Linux gestartet" "$work/pi5"
bash setup.sh stop
echo "Test bestanden"
