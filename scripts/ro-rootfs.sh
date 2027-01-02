#!/usr/bin/env bash
set -euo pipefail

# Toggle Read-Only RootFS (OverlayFS) on Raspberry Pi OS so sudden Tesla power loss
# cannot corrupt the Pi's OS partition.
#
# IMPORTANT:
#   Make sure /data is mounted on its own dedicated partition in /etc/fstab BEFORE
#   enabling OverlayFS; otherwise /data will also be overlaid in RAM and lose changes on reboot!
#
# Usage:
#   sudo bash ro-rootfs.sh enable
#   sudo bash ro-rootfs.sh disable
#   sudo bash ro-rootfs.sh status

ACTION="${1:-status}"

if [[ "${EUID}" -ne 0 ]]; then
  echo "Please run as root: sudo bash $0 ${ACTION}"
  exit 1
fi

if ! command -v raspi-config >/dev/null 2>&1; then
  echo "raspi-config not found. This helper is designed for Raspberry Pi OS."
  exit 1
fi

case "${ACTION}" in
  status)
    if mount | grep -q " on / type overlay "; then
      echo "Read-Only RootFS (OverlayFS): ENABLED"
    else
      echo "Read-Only RootFS (OverlayFS): DISABLED (read-write)"
    fi
    if mountpoint -q /data; then
      echo "/data partition: SEPARATE MOUNT (safe for OverlayFS)"
    else
      echo "WARNING: /data is currently inside '/' (NOT a separate partition)."
      echo "         Create a separate XFS (recommended: mkfs.xfs -m reflink=1) or ext4 partition mounted at /data before enabling OverlayFS."
    fi
    ;;
  enable)
    if ! mountpoint -q /data; then
      echo "REFUSING TO ENABLE: /data is not a separate mountpoint!"
      echo "If OverlayFS is enabled while /data lives on '/', teslacam.img and config changes"
      echo "will be stored in RAM and lost on power-off."
      echo "Mount a dedicated SD partition on /data in /etc/fstab first, then re-run."
      exit 1
    fi
    # Ensure NetworkManager Wi-Fi profiles persist on /data under Read-Only RootFS
    mkdir -p /data/config/nm-connections
    chmod 700 /data/config/nm-connections
    if [[ -d /etc/NetworkManager/system-connections ]]; then
      cp -an /etc/NetworkManager/system-connections/. /data/config/nm-connections/ 2>/dev/null || true
    fi
    if ! grep -q "/data/config/nm-connections" /etc/fstab; then
      echo "/data/config/nm-connections /etc/NetworkManager/system-connections none bind,x-systemd.requires-mounts-for=/data 0 0" >> /etc/fstab
      mount /etc/NetworkManager/system-connections || true
    fi
    echo "Enabling OverlayFS read-only root filesystem..."
    raspi-config nonint do_overlayfs 0
    echo "Enabled! Reboot to activate: sudo reboot"
    ;;
  disable)
    echo "Disabling OverlayFS read-only root filesystem..."
    raspi-config nonint do_overlayfs 1
    echo "Disabled! Reboot to return to read-write mode: sudo reboot"
    ;;
  *)
    echo "Usage: sudo bash $0 [status|enable|disable]"
    exit 1
    ;;
esac
