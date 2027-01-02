#!/bin/sh
# Collects what the Pi 5 loads over the network: build-boot.sh AGENT BUSYBOX OUTDIR [MODULE.ko ...]
# AGENT and BUSYBOX are static arm64 programs. The kernel is Raspberry Pi's own, at a pinned commit.
set -eu
commit=12eeaa12865869b07db760f4bbb7507ec6f1976c
agent="$1"; busybox="$2"; out="$3"; shift 3
mkdir -p "$out/overlays"
for f in kernel_2712.img LICENCE.broadcom COPYING.linux \
  bcm2712-rpi-5-b.dtb bcm2712d0-rpi-5-b.dtb bcm2712-d-rpi-5-b.dtb bcm2712-rpi-500.dtb \
  bcm2712-rpi-cm5-cm4io.dtb bcm2712-rpi-cm5-cm5io.dtb bcm2712-rpi-cm5l-cm4io.dtb bcm2712-rpi-cm5l-cm5io.dtb \
  overlays/overlay_map.dtb overlays/hat_map.dtb overlays/bcm2712d0.dtbo; do
  [ -s "$out/$f" ] || curl -fsSL --retry 5 -o "$out/$f" "https://raw.githubusercontent.com/raspberrypi/firmware/$commit/boot/$f"
done
# The Pi 5's bootloader, needed to change its boot order for good. It only goes to a Pi after a confirmation in the browser.
eeprom=https://raw.githubusercontent.com/raspberrypi/rpi-eeprom/21f50c3f080d2429ecb0d29f5a428ebb6c234dc8
mkdir -p "$out/eeprom"
[ -s "$out/eeprom/pieeprom.bin" ] || curl -fsSL --retry 5 -o "$out/eeprom/pieeprom.bin" "$eeprom/firmware-2712/default/pieeprom-2026-12-02.bin"
[ -s "$out/eeprom/LICENSE" ] || curl -fsSL --retry 5 -o "$out/eeprom/LICENSE" "$eeprom/LICENSE"
echo "$(sha256sum < "$out/eeprom/pieeprom.bin")" | grep -q "^fe6328c136ec79210c8f025b2889b3b924e0a04b1af6f427d7cf078295ca1adc" || { echo "Bootloader-Image ist beschädigt"; exit 1; }
cat > "$out/config.txt" <<EOF
[all]
kernel=kernel_2712.img
initramfs initramfs.gz followkernel
os_check=0
auto_initramfs=0
enable_uart=1
# the SSD, also behind a HAT that doesn't announce itself
dtparam=pciex1
EOF
root="$(mktemp -d)"
mkdir -p "$root/bin" "$root/dev" "$root/proc" "$root/sys" "$root/etc" "$root/tmp" "$root/modules"
install -m 755 "$agent" "$root/init"
install -m 755 "$busybox" "$root/bin/busybox"
ln -s busybox "$root/bin/sh"
cat > "$root/udhcpc.sh" <<'EOF'
#!/bin/sh
b=/bin/busybox
[ "$1" = bound ] || [ "$1" = renew ] || exit 0
for d in $dns; do echo "nameserver $d"; done > /etc/resolv.conf
$b ip addr flush dev "$interface"
$b ip addr add "$ip/${mask:-24}" dev "$interface"
for r in $router; do $b ip route add default via "$r" dev "$interface"; break; done
exit 0
EOF
chmod 755 "$root/udhcpc.sh"
for m in "$@"; do cp "$m" "$root/modules/"; done
(cd "$root" && find . | sort | cpio -o -H newc -R 0:0 --quiet | gzip -9n) > "$out/initramfs.gz"
rm -rf "$root"
ls -la "$out"
