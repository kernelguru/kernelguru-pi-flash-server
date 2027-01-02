#!/bin/bash
# Makes a disk with damaged file systems for the rescue test: rescue-disk.sh FILE ARM64_BUSYBOX
set -euo pipefail
disk="$1"; busybox="$2"; t="$(mktemp -d)"
: > "$disk"; truncate -s 1G "$disk"
sgdisk -n1:0:+64M -t1:0700 -n2:0:+128M -n3:0:+128M -t3:0700 -n4:0:+64M -t4:0700 -n5:0:+256M "$disk" >/dev/null
part() { # number, file
  dd if="$2" of="$disk" bs=1M seek="$(($(sgdisk -i "$1" "$disk" | awk '/^First/{print $3}') / 2048))" conv=notrunc status=none
}
echo "Hallo Rettung" > "$t/text.txt"
truncate -s 64M "$t/1"; mkfs.vfat -F 32 "$t/1" >/dev/null; mcopy -i "$t/1" "$t/text.txt" ::config.txt
# a small installed system; the wrong link count is damage that e2fsck repairs
mkdir -p "$t/root"/{bin,etc,dev,proc,sys,run,boot/firmware,root}
install -m 755 "$busybox" "$t/root/bin/busybox"; ln -s busybox "$t/root/bin/sh"; ln -s busybox "$t/root/bin/passwd"; ln -s busybox "$t/root/bin/ls"
echo 'PRETTY_NAME="Test"' > "$t/root/etc/os-release"; echo 'root:x:0:0:root:/root:/bin/sh' > "$t/root/etc/passwd"; echo 'root:alt:0:0:99999:7:::' > "$t/root/etc/shadow"
truncate -s 128M "$t/2"; mkfs.ext4 -q -d "$t/root" "$t/2"; debugfs -w -R "set_inode_field /etc links_count 9" "$t/2" 2>/dev/null
truncate -s 128M "$t/3"; mkntfs -q -F -L Windows "$t/3" >/dev/null 2>&1; ntfscp -q "$t/3" "$t/text.txt" text.txt >/dev/null
truncate -s 64M "$t/4"; mkfs.exfat "$t/4" >/dev/null
for n in 1 2 3 4; do part $n "$t/$n"; done
rm -rf "${t:?}"
