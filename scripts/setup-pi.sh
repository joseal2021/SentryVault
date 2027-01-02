#!/usr/bin/env bash
set -euo pipefail

# SentryVault Automated Provisioning Script for Raspberry Pi Zero 2 W
# Usage:
#   sudo bash setup-pi.sh [--size-gb 30] [--media-size-gb 16] [--fs vfat|exfat] [--binary ./sentryvault-linux-arm64] [--hostname sentryvault]
#
# Tip: Format /data as XFS (`mkfs.xfs -m reflink=1`) for zero-downtime snapshots & live 4-camera video viewing!

SIZE_GB=""
MEDIA_SIZE_GB=""
FS_TYPE="vfat"
BINARY_PATH=""
TARGET_HOST="sentryvault"
DATA_DIR="/data"
MOUNT_POINT="/mnt/teslacam"
MEDIA_MOUNT_POINT="/mnt/teslamedia"

while [[ $# -gt 0 ]]; do
  case "$1" in
    --size-gb)       SIZE_GB="$2"; shift 2 ;;
    --media-size-gb) MEDIA_SIZE_GB="$2"; shift 2 ;;
    --fs)            FS_TYPE="$2"; shift 2 ;;
    --binary)        BINARY_PATH="$2"; shift 2 ;;
    --hostname)      TARGET_HOST="$2"; shift 2 ;;
    --data-dir)      DATA_DIR="$2"; shift 2 ;;
    *) echo "Unknown option: $1"; exit 1 ;;
  esac
done

if [[ "${EUID}" -ne 0 ]]; then
  echo "Please run as root: sudo bash $0"
  exit 1
fi

if [[ "${FS_TYPE}" != "exfat" && "${FS_TYPE}" != "vfat" ]]; then
  echo "Unsupported --fs '${FS_TYPE}'. Use 'exfat' or 'vfat'."
  exit 1
fi

echo "==> [1/6] Installing required packages (rclone, ffmpeg, xfsprogs, dnsmasq-base, exfatprogs, dosfstools, avahi-daemon, iw, network-manager)..."
apt-get update -qq
apt-get install -y -qq curl ca-certificates rclone ffmpeg xfsprogs dnsmasq-base exfatprogs dosfstools fdisk avahi-daemon iw network-manager
# wireless-tools was removed in Debian Trixie; install best-effort for older Bookworm setups
apt-get install -y -qq wireless-tools 2>/dev/null || true

echo "==> [1b/6] Configuring NetworkManager captive portal DNS redirect + cellular passthrough..."
mkdir -p /etc/NetworkManager/dnsmasq-shared.d
cat <<'EOF' > /etc/NetworkManager/dnsmasq-shared.d/sentryvault-captive.conf
# Redirect all DNS queries to SentryVault setup portal while AP hotspot is active
address=/#/192.168.4.1
# Tell phones not to route internet over this AP so cellular LTE/5G stays active
dhcp-option=3
EOF

# Persist Wi-Fi profiles on /data when /data is a separate partition (survives Read-Only RootFS)
if mountpoint -q "${DATA_DIR}"; then
  mkdir -p "${DATA_DIR}/config/nm-connections"
  chmod 700 "${DATA_DIR}/config/nm-connections"
  if [[ -d /etc/NetworkManager/system-connections ]]; then
    cp -an /etc/NetworkManager/system-connections/. "${DATA_DIR}/config/nm-connections/" 2>/dev/null || true
  fi
  if ! grep -q "${DATA_DIR}/config/nm-connections" /etc/fstab; then
    echo "${DATA_DIR}/config/nm-connections /etc/NetworkManager/system-connections none bind,x-systemd.requires-mounts-for=${DATA_DIR} 0 0" >> /etc/fstab
    mount /etc/NetworkManager/system-connections || true
  fi
fi

echo "==> [2/6] Configuring hostname (${TARGET_HOST}.local)..."
if command -v hostnamectl >/dev/null 2>&1; then
  hostnamectl set-hostname "${TARGET_HOST}" || true
fi
systemctl enable --now NetworkManager || true
systemctl enable --now avahi-daemon

echo "==> [3/6] Enabling USB OTG Gadget (dwc2 + g_ether boot workaround + libcomposite) & power optimizations..."
BOOT_CFG="/boot/firmware/config.txt"
CMDLINE_FILE="/boot/firmware/cmdline.txt"
[[ -f "${BOOT_CFG}" ]] || BOOT_CFG="/boot/config.txt"
[[ -f "${CMDLINE_FILE}" ]] || CMDLINE_FILE="/boot/cmdline.txt"

append_if_missing() {
  local line="$1"
  local file="$2"
  grep -qxF "${line}" "${file}" 2>/dev/null || echo "${line}" >> "${file}"
}

append_if_missing "# SentryVault USB OTG & power saving" "${BOOT_CFG}"
append_if_missing "[all]" "${BOOT_CFG}"
append_if_missing "dtoverlay=dwc2,dr_mode=peripheral" "${BOOT_CFG}"
append_if_missing "dtoverlay=disable-bt" "${BOOT_CFG}"
append_if_missing "hdmi_blanking=2" "${BOOT_CFG}"

# Boot-time dwc2 + g_ether prevents 60s USB VID=0x0000 enumeration stall before userspace loads ConfigFS
if [[ -f "${CMDLINE_FILE}" ]]; then
  if ! grep -q "dwc_otg.lpm_enable=0" "${CMDLINE_FILE}"; then
    sed -i 's/$/ dwc_otg.lpm_enable=0/' "${CMDLINE_FILE}"
  fi
  if ! grep -q "modules-load=dwc2" "${CMDLINE_FILE}"; then
    sed -i 's/rootwait/rootwait modules-load=dwc2,g_ether/' "${CMDLINE_FILE}"
  fi
fi

append_if_missing "dwc2" /etc/modules
append_if_missing "libcomposite" /etc/modules

wait_part_dev() {
  local loopdev="$1"
  local partdev="${loopdev}p1"
  udevadm settle --timeout=5 2>/dev/null || true
  local i=0
  while [[ ! -b "${partdev}" && "${i}" -lt 20 ]]; do
    sleep 0.1
    i=$((i + 1))
  done
  echo "${partdev}"
}

create_partitioned_image() {
  local img_path="$1"
  local size_gb="$2"
  local label="$3"
  local fs="$4"
  local tmp_img="${img_path}.tmp"
  local loopdev=""

  cleanup_img() {
    if [[ -n "${loopdev}" ]]; then
      losetup -d "${loopdev}" 2>/dev/null || true
      loopdev=""
    fi
    rm -f "${tmp_img}"
  }

  rm -f "${tmp_img}"
  echo "    Allocating ${size_gb}G MBR-partitioned image (${fs}) at ${img_path}..."
  if command -v fallocate >/dev/null 2>&1; then
    fallocate -l "${size_gb}G" "${tmp_img}" || { cleanup_img; return 1; }
  else
    dd if=/dev/zero of="${tmp_img}" bs=1M count="$((size_gb * 1024))" status=progress || { cleanup_img; return 1; }
  fi

  # Create proper MBR partition table (preferred by Tesla MCU over raw superfloppy)
  if [[ "${fs}" == "exfat" ]]; then
    echo "type=7" | sfdisk "${tmp_img}" >/dev/null || { cleanup_img; return 1; }
  else
    echo "type=c" | sfdisk "${tmp_img}" >/dev/null || { cleanup_img; return 1; }
  fi

  loopdev=$(losetup --show -f -P "${tmp_img}") || { cleanup_img; return 1; }
  local partdev
  partdev=$(wait_part_dev "${loopdev}")
  if [[ "${fs}" == "exfat" ]]; then
    mkfs.exfat -L "${label}" "${partdev}" || { cleanup_img; return 1; }
  else
    mkfs.vfat -F 32 -n "${label}" "${partdev}" || { cleanup_img; return 1; }
  fi
  losetup -d "${loopdev}"
  loopdev=""
  mv -f "${tmp_img}" "${img_path}"
}

echo "==> [4/6] Preparing ${DATA_DIR} directories and Dual-LUN backing images..."
mkdir -p "${DATA_DIR}/bin" "${DATA_DIR}/config" "${DATA_DIR}/state" "${DATA_DIR}/backing" "${DATA_DIR}/media_staging" "${DATA_DIR}/tmp" "${MOUNT_POINT}" "${MEDIA_MOUNT_POINT}" /mnt/teslacam-snap

AVAIL_GB=$(df -BG --output=avail "${DATA_DIR}" | tail -n 1 | tr -dc '0-9')
IMG_PATH="${DATA_DIR}/backing/teslacam.img"
MEDIA_IMG_PATH="${DATA_DIR}/backing/music.img"

if [[ -z "${MEDIA_SIZE_GB}" ]]; then
  if [[ "${AVAIL_GB}" -ge 64 ]]; then
    MEDIA_SIZE_GB=$(( AVAIL_GB * 20 / 100 ))
  elif [[ "${AVAIL_GB}" -ge 24 ]]; then
    MEDIA_SIZE_GB=4
  else
    MEDIA_SIZE_GB=0
  fi
fi

if [[ ! -f "${IMG_PATH}" ]]; then
  if [[ -z "${SIZE_GB}" ]]; then
    USABLE_GB=$(( AVAIL_GB - 4 - MEDIA_SIZE_GB ))
    if [[ "${USABLE_GB}" -lt 4 ]]; then
      echo "ERROR: Not enough free space (${AVAIL_GB} GB) in ${DATA_DIR} to create teslacam.img."
      echo "       Free up space or specify --size-gb / --media-size-gb explicitly."
      exit 1
    fi
    SIZE_GB=$(( USABLE_GB * 90 / 100 ))
    if [[ "${SIZE_GB}" -lt 4 ]]; then
      SIZE_GB=4
    fi
  fi

  create_partitioned_image "${IMG_PATH}" "${SIZE_GB}" "TESLACAM" "${FS_TYPE}"

  echo "    Initializing TeslaCam & TeslaTrackMode directories..."
  LOOP_CAM=$(losetup --show -f -P "${IMG_PATH}")
  PART_CAM=$(wait_part_dev "${LOOP_CAM}")
  mount "${PART_CAM}" "${MOUNT_POINT}"
  mkdir -p "${MOUNT_POINT}/TeslaCam/SentryClips" \
           "${MOUNT_POINT}/TeslaCam/SavedClips" \
           "${MOUNT_POINT}/TeslaCam/RecentClips" \
           "${MOUNT_POINT}/TeslaTrackMode"
  touch "${MOUNT_POINT}/.metadata_never_index"
  sync
  umount "${MOUNT_POINT}"
  losetup -d "${LOOP_CAM}"
else
  echo "    TeslaCam image ${IMG_PATH} already exists — skipping creation."
fi

if [[ ! -f "${MEDIA_IMG_PATH}" && "${MEDIA_SIZE_GB}" -gt 0 ]]; then
  create_partitioned_image "${MEDIA_IMG_PATH}" "${MEDIA_SIZE_GB}" "TESLAMEDIA" "${FS_TYPE}"

  echo "    Initializing Tesla Media directory structure..."
  LOOP_MED=$(losetup --show -f -P "${MEDIA_IMG_PATH}")
  PART_MED=$(wait_part_dev "${LOOP_MED}")
  mount "${PART_MED}" "${MEDIA_MOUNT_POINT}"
  mkdir -p "${MEDIA_MOUNT_POINT}/Music" \
           "${MEDIA_MOUNT_POINT}/Audiobooks" \
           "${MEDIA_MOUNT_POINT}/Playlists" \
           "${MEDIA_MOUNT_POINT}/Podcasts" \
           "${MEDIA_MOUNT_POINT}/Boombox" \
           "${MEDIA_MOUNT_POINT}/LightShow"
  touch "${MEDIA_MOUNT_POINT}/.metadata_never_index"
  sync
  umount "${MEDIA_MOUNT_POINT}"
  losetup -d "${LOOP_MED}"
else
  echo "    Media image skipped (already exists or --media-size-gb 0)."
fi

echo "==> [5/6] Installing SentryVault binary (persistent in ${DATA_DIR}/bin) & systemd service..."
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
if [[ -z "${BINARY_PATH}" ]]; then
  if [[ -f "${SCRIPT_DIR}/sentryvault-linux-arm64" ]]; then
    BINARY_PATH="${SCRIPT_DIR}/sentryvault-linux-arm64"
  elif [[ -f "./sentryvault-linux-arm64" ]]; then
    BINARY_PATH="./sentryvault-linux-arm64"
  elif [[ -f "${SCRIPT_DIR}/sentryvault-linux-armv7" ]]; then
    BINARY_PATH="${SCRIPT_DIR}/sentryvault-linux-armv7"
  elif [[ -f "./sentryvault-linux-armv7" ]]; then
    BINARY_PATH="./sentryvault-linux-armv7"
  fi
fi

# Install to ${DATA_DIR}/bin/sentryvault and symlink /usr/local/bin/sentryvault so
# 1-click OTA self-updates persist across reboots even under Read-Only RootFS (OverlayFS).
if [[ -n "${BINARY_PATH}" && -f "${BINARY_PATH}" ]]; then
  install -m 0755 "${BINARY_PATH}" "${DATA_DIR}/bin/sentryvault"
  ln -sfn "${DATA_DIR}/bin/sentryvault" /usr/local/bin/sentryvault
else
  echo "    NOTE: No sentryvault binary found yet. Copy it to ${DATA_DIR}/bin/sentryvault, run 'sudo chmod +x ${DATA_DIR}/bin/sentryvault', and symlink /usr/local/bin/sentryvault."
fi

if [[ -f "${SCRIPT_DIR}/ro-rootfs.sh" ]]; then
  install -m 0755 "${SCRIPT_DIR}/ro-rootfs.sh" "${DATA_DIR}/bin/ro-rootfs.sh"
fi

echo "    Installing latest official yt-dlp (SHA-256 verified) into ${DATA_DIR}/bin/yt-dlp..."
YTDLP_ARCH="$(uname -m)"
case "${YTDLP_ARCH}" in
  aarch64|arm64) YTDLP_ASSET="yt-dlp_linux_aarch64" ;;
  armv7l|armv6l) YTDLP_ASSET="yt-dlp_linux_armv7l" ;;
  *)             YTDLP_ASSET="yt-dlp" ;;
esac
YTDLP_OK="false"
if curl -fsSL "https://github.com/yt-dlp/yt-dlp/releases/latest/download/${YTDLP_ASSET}" -o "${DATA_DIR}/bin/yt-dlp.tmp" && \
   curl -fsSL "https://github.com/yt-dlp/yt-dlp/releases/latest/download/SHA2-256SUMS" -o "${DATA_DIR}/bin/yt-dlp.sums"; then
  EXP_SHA="$(awk -v target="${YTDLP_ASSET}" '{ name=$2; sub(/^\*/, "", name); if (name == target) { print tolower($1); exit } }' "${DATA_DIR}/bin/yt-dlp.sums")"
  ACT_SHA="$(sha256sum "${DATA_DIR}/bin/yt-dlp.tmp" | awk '{print tolower($1)}')"
  if [[ -n "${EXP_SHA}" && "${EXP_SHA}" == "${ACT_SHA}" ]]; then
    chmod 0755 "${DATA_DIR}/bin/yt-dlp.tmp"
    mv -f "${DATA_DIR}/bin/yt-dlp.tmp" "${DATA_DIR}/bin/yt-dlp"
    ln -sfn "${DATA_DIR}/bin/yt-dlp" /usr/local/bin/yt-dlp
    YTDLP_OK="true"
    echo "    yt-dlp verified & installed: $("${DATA_DIR}/bin/yt-dlp" --version 2>/dev/null || echo 'ready') (${ACT_SHA:0:12}...)"
  else
    echo "    WARN: yt-dlp SHA-256 mismatch — discarding download"
  fi
fi
rm -f "${DATA_DIR}/bin/yt-dlp.tmp" "${DATA_DIR}/bin/yt-dlp.sums"
if [[ "${YTDLP_OK}" != "true" ]]; then
  apt-get install -y -qq yt-dlp || echo "    NOTE: Could not install yt-dlp; use Settings -> Diagnostics -> Update yt-dlp later."
fi

if [[ -f "${SCRIPT_DIR}/sentryvault.service" && "${DATA_DIR}" == "/data" ]]; then
  install -m 0644 "${SCRIPT_DIR}/sentryvault.service" /etc/systemd/system/sentryvault.service
else
  cat <<EOF > /etc/systemd/system/sentryvault.service
[Unit]
Description=SentryVault TeslaCam USB Gadget & Cloud Backup Daemon
After=local-fs.target NetworkManager.service avahi-daemon.service
Wants=NetworkManager.service
RequiresMountsFor=${DATA_DIR}

[Service]
Type=simple
User=root
ExecStart=${DATA_DIR}/bin/sentryvault -data ${DATA_DIR} -listen :80
Restart=always
RestartSec=5
KillSignal=SIGTERM
TimeoutStopSec=30
Environment=GOMEMLIMIT=128MiB
Environment=GOGC=50
Environment=TMPDIR=${DATA_DIR}/tmp

[Install]
WantedBy=multi-user.target
EOF
fi

systemctl daemon-reload
systemctl enable sentryvault.service

echo "==> [6/6] Setup complete!"
echo ""
echo "Next steps:"
echo "  1. Reboot the Pi so dwc2 USB OTG activates:   sudo reboot"
echo "  2. Open the dashboard on your home Wi-Fi:     http://${TARGET_HOST}.local"
echo "  3. Add your NAS / Google Drive / S3 destination & test connection."
echo "  4. (Recommended) Move /data to a dedicated partition and run 'sudo bash ${DATA_DIR}/bin/ro-rootfs.sh enable'"
echo "     to protect the Pi OS from sudden Tesla power-offs (OTA updates still persist in ${DATA_DIR}/bin)."
echo "  5. Plug a short, quality micro-USB DATA cable into the Pi Zero 2 W's USB (data) port"
echo "     (NOT PWR IN) and connect it to your Tesla glovebox/console USB port."
