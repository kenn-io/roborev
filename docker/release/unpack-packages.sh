#!/bin/sh
# Unpack Debian packages and their dependencies into a directory that is copied
# onto a distroless base. It runs no package scripts and no target binaries, so
# the build platform can assemble any target architecture.
#
# Usage: unpack-packages.sh ARCH BASE_STATUS_DIR OUT_DIR PACKAGE...
#
# BASE_STATUS_DIR is the base image's /var/lib/dpkg/status.d. Its packages count
# as installed. The unpacked packages are recorded in OUT_DIR the same way, so
# image scanners report them.
set -eu

arch=$1 base_status=$2 out=$3
shift 3

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/lists/partial" "$work/debs/partial" "$out/var/lib/dpkg/status.d"

for package in "$base_status"/*; do
  case $package in *.md5sums) continue ;; esac
  sed -E '/^(Pre-Depends|Depends):/d; /^$/d' "$package"
  printf 'Status: install ok installed\n\n'
done > "$work/status"
# Only package scripts and Git's Perl commands need these. Counting them as
# installed keeps them out of the image.
for package in adduser debconf init-system-helpers liberror-perl passwd perl; do
  printf 'Package: %s\nVersion: 999:0\nArchitecture: all\nMulti-Arch: foreign\nMaintainer: none\nDescription: stub\nStatus: install ok installed\n\n' "$package"
done >> "$work/status"

apt_target() {
  apt-get -q -o APT::Architecture="$arch" -o APT::Architectures::="$arch" \
    -o APT::Sandbox::User=root -o Dir::State::status="$work/status" \
    -o Dir::State::lists="$work/lists" -o Dir::Cache::archives="$work/debs" "$@"
}
apt_target update
apt_target install -y --no-install-recommends --download-only "$@"

for deb in "$work"/debs/*.deb; do
  dpkg-deb -x "$deb" "$out"
  record=$out/var/lib/dpkg/status.d/$(dpkg-deb -f "$deb" Package)
  dpkg-deb -f "$deb" > "$record"
  dpkg-deb -I "$deb" md5sums > "$record.md5sums"
done
find "$out" -type f -perm /6000 -exec chmod a-s {} +

# Debian's slim images leave out the same documentation and translations.
find "$out/usr/share/doc" -mindepth 1 ! -type d ! -name copyright -delete
find "$out/usr/share/doc" -mindepth 1 -type d -empty -delete
rm -rf "$out/etc/skel" "$out/usr/share/bash-completion" "$out/usr/share/info" \
  "$out/usr/share/lintian" "$out/usr/share/locale" "$out/usr/share/man"
