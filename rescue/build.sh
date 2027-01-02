#!/bin/sh
# Builds the rescue system, an Alpine Linux for arm64 that runs from memory: rescue/build.sh OUTDIR
# Needs apk (or APK=/path/to/apk.static), and the keys in KEYS. Nothing of it runs here, so any computer will do.
set -eu
out="$1"; here="$(cd "$(dirname "$0")" && pwd)"
apk="${APK:-apk}"; keys="${KEYS:-/usr/share/apk/keys/aarch64}"; alpine="${ALPINE:-https://dl-cdn.alpinelinux.org/alpine/latest-stable}"
commit=12eeaa12865869b07db760f4bbb7507ec6f1976c # as in build-boot.sh
modules="https://raw.githubusercontent.com/raspberrypi/firmware/$commit/modules/6.18.33-v8-16k%2B/kernel"
root="$(mktemp -d)"
"$apk" --arch aarch64 --root "$root" --initdb --no-scripts --no-cache --keys-dir "$keys" -X "$alpine/main" -X "$alpine/community" add \
  alpine-baselayout alpine-keys apk-tools busybox busybox-binsh musl-utils bash tini ncurses-terminfo-base ca-certificates-bundle \
  openssh-server openssh-client openssh-keygen openssh-sftp-server rsync curl \
  e2fsprogs e2fsprogs-extra dosfstools exfatprogs btrfs-progs xfsprogs f2fs-tools ntfs-3g ntfs-3g-progs \
  parted sgdisk sfdisk cfdisk lsblk blkid wipefs findmnt mount umount testdisk ddrescue smartmontools nvme-cli \
  nano less pv tmux zstd xz file pciutils usbutils kbd-bkeymaps
cp -R "$here/files/." "$root/"
chmod 755 "$root/usr/local/bin/rettung" "$root/etc/rescue/start" "$root/etc/rescue/shell"
printf '%s/main\n%s/community\n' "$alpine" "$alpine" > "$root/etc/apk/repositories"
# Packages would do this with scripts, which can't run here.
sed -i 's|^\(root:.*:\)[^:]*$|\1/bin/bash|' "$root/etc/passwd"
sed -i 's|^root:[^:]*:|root:*:|' "$root/etc/shadow" # no login before the start script has set the password
grep -q '^sshd:' "$root/etc/passwd" || echo 'sshd:x:22:22:sshd:/dev/null:/sbin/nologin' >> "$root/etc/passwd"
grep -q '^sshd:' "$root/etc/group" || echo 'sshd:x:22:' >> "$root/etc/group"
mkdir -p "$root/lib/rescue"
# What Raspberry Pi's kernel doesn't have built in
for m in fs/fuse/fuse fs/ntfs3/ntfs3 fs/exfat/exfat fs/xfs/xfs fs/btrfs/btrfs crypto/xor arch/arm64/lib/xor-neon lib/raid6/raid6_pq \
  crypto/crc32c-cryptoapi crypto/blake2b_generic crypto/xxhash_generic fs/nls/nls_iso8859-1 fs/nls/nls_utf8 drivers/hid/hid-apple; do
  file="$root/lib/rescue/$(basename "$m").ko"
  curl -fsSL --retry 5 -o "$file.xz" "$modules/$m.ko.xz"
  xz -d "$file.xz"
done
mkdir -p "$out"
tar -C "$root" -cf "$root.tar" --owner 0 --group 0 . # not in a pipe, which would hide an error
for f in bin/busybox usr/sbin/sshd usr/local/bin/rettung lib/rescue/fuse.ko; do
  tar -tf "$root.tar" "./$f" >/dev/null
done
gzip -9c "$root.tar" > "$out/rescue.tar.gz"
rm -f "$root.tar"
rm -rf "${root:?}"
ls -la "$out/rescue.tar.gz"
