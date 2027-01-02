#!/bin/bash
# Starts Raspberry Pi's own kernel, with its 16K pages, with the rescue system and tries its programs and drivers:
# rescue-pi.sh DIRECTORY_WITH_BOOT_FILES ARM64_BUSYBOX
set -euo pipefail
boot="$1"; t="$(mktemp -d)"; mkdir -p "$t/root"/{bin,dev,rescue}
install -m 755 "$2" "$t/root/bin/busybox"; ln -s busybox "$t/root/bin/sh"; cp "$boot/rescue.tar.gz" "$t/root/"
cat > "$t/root/init" <<'I' # unpacks it like the real small Linux
#!/bin/sh
b=/bin/busybox
$b mount -t devtmpfs dev /dev; exec >/dev/console 2>&1
$b mount -t tmpfs tmpfs /rescue
$b tar -xzf /rescue.tar.gz -C /rescue
$b cp /check /rescue/check
for d in dev:devtmpfs proc:proc sys:sysfs; do $b mount -t ${d#*:} x /rescue/${d%:*}; done
$b chroot /rescue /bin/busybox sh /check
$b sync; $b poweroff -f
I
cat > "$t/root/check" <<'I'
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
/bin/busybox --install -s; ln -s /proc/self/fd /dev/fd
bad=0
for pass in 1 2 3 4; do for m in /lib/rescue/*.ko; do insmod $m 2>/dev/null; done; done
for m in fuse ntfs3 exfat xfs btrfs; do grep -q "^$m " /proc/modules || { echo "Treiber $m fehlt"; bad=1; }; done
mkdir -p /mnt /tmp /run; cd /tmp
try() { "$@" >/tmp/o 2>&1 || { echo "geht nicht: $*"; cat /tmp/o; bad=1; }; }
for c in "ddrescue --version" "testdisk /version" "smartctl --version" "nvme version" "sgdisk --version" "parted --version" "rsync --version" \
  "nano --version" "tmux -V" "curl --version" "btrfs --version" "ssh -V" "apk --version" "bash --version" "file /bin/bash" "lsblk --version" "ssh-keygen -q -t ed25519 -N -f /tmp/k"; do
  case "$c" in ssh-keygen*) try ssh-keygen -q -t ed25519 -N "" -f /tmp/k ;; *) try $c ;; esac
done
for art in ext4 vfat exfat ntfs btrfs xfs; do
  rm -f /tmp/d; truncate -s 400M /tmp/d
  case $art in ntfs) try mkntfs -F -q /tmp/d ;; btrfs) try mkfs.btrfs -q /tmp/d ;; xfs) try mkfs.xfs -q /tmp/d ;; *) try mkfs.$art /tmp/d ;; esac
  dev="$(losetup -f)"; losetup "$dev" /tmp/d
  try rettung schreiben "$dev"; echo "Größe" > "/mnt/${dev##*/}/Größe ü.txt"; try rettung aus
  try rettung pruefen "$dev"
  try rettung lesen "$dev"; [ "$(cat "/mnt/${dev##*/}/Größe ü.txt")" = "Größe" ] || { echo "$art: falscher Inhalt"; bad=1; }; try rettung aus
  losetup -d "$dev"; echo "$art geprüft"
done
echo "Seitengröße $(getconf PAGESIZE 2>/dev/null), $(uname -r)"
[ $bad = 0 ] && echo "PI-KERNEL IN ORDNUNG"
I
chmod 755 "$t/root/init"
(cd "$t/root" && find . | cpio -o -H newc -R 0:0 --quiet | gzip -1) > "$t/initrd"
timeout -k 2 300 qemu-system-aarch64 -M virt,gic-version=2 -cpu cortex-a76 -smp 4 -m 2048 -display none -monitor none -no-reboot -serial "file:$t/serial" \
  -kernel "$boot/kernel_2712.img" -initrd "$t/initrd" -append "console=ttyAMA0 quiet loglevel=3" </dev/null || true
tr -d '\r' < "$t/serial" | tail -40
grep -q "PI-KERNEL IN ORDNUNG" "$t/serial"
rm -rf "${t:?}"
