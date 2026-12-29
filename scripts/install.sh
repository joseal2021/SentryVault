#!/usr/bin/env bash
set -euo pipefail

# SentryVault One-Command Raspberry Pi Installer
# Downloads the latest GitHub Release binary + provisioning scripts and runs setup-pi.sh.
#
# Public repo usage:
#   curl -fsSL https://raw.githubusercontent.com/joseal2021/SentryVault/main/scripts/install.sh | sudo bash
#
# Private repo usage (requires a read-only GitHub PAT with Contents: Read):
#   curl -fsSL -H "Authorization: Bearer $GITHUB_TOKEN" \
#     https://raw.githubusercontent.com/joseal2021/SentryVault/main/scripts/install.sh | \
#     sudo GITHUB_TOKEN="$GITHUB_TOKEN" bash
#
# Optional flags:
#   --repo owner/name      GitHub repository (default: joseal2021/SentryVault)
#   --version v0.2.0       Install a specific release tag instead of latest
#   --token ghp_...        GitHub Personal Access Token (or set GITHUB_TOKEN env var)
#   --size-gb N            Forwarded to setup-pi.sh
#   --media-size-gb N      Forwarded to setup-pi.sh
#   --fs vfat|exfat        Forwarded to setup-pi.sh (default: vfat)
#   --hostname NAME        Forwarded to setup-pi.sh (default: sentryvault)
#   --data-dir PATH        Forwarded to setup-pi.sh (default: /data)

REPO="${SENTRYVAULT_REPO:-joseal2021/SentryVault}"
VERSION="${SENTRYVAULT_VERSION:-latest}"
TOKEN="${GITHUB_TOKEN:-}"
SETUP_ARGS=()

while [[ $# -gt 0 ]]; do
  case "$1" in
    --repo)          REPO="$2"; shift 2 ;;
    --version)       VERSION="$2"; shift 2 ;;
    --token)         TOKEN="$2"; shift 2 ;;
    --size-gb|--media-size-gb|--fs|--hostname|--data-dir)
                     SETUP_ARGS+=("$1" "$2"); shift 2 ;;
    -h|--help)
      sed -n '3,22p' "$0"
      exit 0
      ;;
    *) echo "Unknown option: $1"; exit 1 ;;
  esac
done

if [[ "${EUID}" -ne 0 ]]; then
  echo "Please run as root: sudo bash $0"
  exit 1
fi

ARCH="$(uname -m)"
case "${ARCH}" in
  aarch64|arm64) ASSET_NAME="sentryvault-linux-arm64" ;;
  armv7l|armv6l) ASSET_NAME="sentryvault-linux-armv7" ;;
  *)
    echo "ERROR: Unsupported architecture '${ARCH}'. SentryVault Pi installer expects aarch64 or armv7l."
    exit 1
    ;;
esac

if ! command -v curl >/dev/null 2>&1 || ! command -v python3 >/dev/null 2>&1; then
  echo "==> Installing curl & python3..."
  apt-get update -qq
  apt-get install -y -qq curl ca-certificates python3
fi

TMP_DIR="$(mktemp -d /tmp/sentryvault-install.XXXXXX)"
cleanup() { rm -rf "${TMP_DIR}"; }
trap cleanup EXIT

AUTH_ARGS=()
if [[ -n "${TOKEN}" ]]; then
  AUTH_ARGS=(-H "Authorization: Bearer ${TOKEN}")
fi

if [[ "${VERSION}" == "latest" ]]; then
  RELEASE_API="https://api.github.com/repos/${REPO}/releases/latest"
else
  RELEASE_API="https://api.github.com/repos/${REPO}/releases/tags/${VERSION}"
fi

echo "==> Fetching SentryVault release metadata from ${REPO} (${VERSION})..."
HTTP_CODE="$(curl -sSL -w '%{http_code}' \
  -H "Accept: application/vnd.github+json" \
  -H "User-Agent: SentryVault-Installer" \
  "${AUTH_ARGS[@]}" \
  -o "${TMP_DIR}/release.json" \
  "${RELEASE_API}")"

if [[ "${HTTP_CODE}" != "200" ]]; then
  echo "ERROR: GitHub API returned HTTP ${HTTP_CODE} for ${RELEASE_API}."
  if [[ "${HTTP_CODE}" == "404" && -z "${TOKEN}" ]]; then
    echo "       If '${REPO}' is a private repository, pass GITHUB_TOKEN or --token <PAT>."
  fi
  exit 1
fi

eval "$(python3 - "${TMP_DIR}/release.json" "${ASSET_NAME}" <<'PYEOF'
import json, shlex, sys

with open(sys.argv[1], "r", encoding="utf-8") as f:
    rel = json.load(f)

wanted = {
    "BIN_URL": sys.argv[2],
    "SUMS_URL": "SHA256SUMS",
    "SETUP_URL": "setup-pi.sh",
    "ROROOT_URL": "ro-rootfs.sh",
    "SERVICE_URL": "sentryvault.service",
}
tag = rel.get("tag_name", "")
print(f"RELEASE_TAG={shlex.quote(tag)}")

assets = {a.get("name", ""): a.get("url", "") for a in rel.get("assets", [])}
for var, name in wanted.items():
    print(f"{var}={shlex.quote(assets.get(name, ''))}")
PYEOF
)"

if [[ -z "${BIN_URL}" ]]; then
  echo "ERROR: Release ${RELEASE_TAG} does not contain asset '${ASSET_NAME}'."
  exit 1
fi

download_asset() {
  local api_url="$1"
  local dest="$2"
  local fallback_path="$3"

  if [[ -n "${api_url}" ]]; then
    curl -fsSL \
      -H "Accept: application/octet-stream" \
      -H "User-Agent: SentryVault-Installer" \
      "${AUTH_ARGS[@]}" \
      -o "${dest}" \
      "${api_url}"
    return 0
  fi

  if [[ -n "${fallback_path}" ]]; then
    local ref="${RELEASE_TAG:-main}"
    curl -fsSL \
      -H "Accept: application/vnd.github.raw" \
      -H "User-Agent: SentryVault-Installer" \
      "${AUTH_ARGS[@]}" \
      -o "${dest}" \
      "https://api.github.com/repos/${REPO}/contents/${fallback_path}?ref=${ref}"
    return 0
  fi

  return 1
}

echo "==> Downloading ${ASSET_NAME} (${RELEASE_TAG})..."
download_asset "${BIN_URL}" "${TMP_DIR}/${ASSET_NAME}" ""

# Verify ELF magic bytes (0x7f 45 4c 46)
MAGIC="$(head -c 4 "${TMP_DIR}/${ASSET_NAME}" | od -An -tx1 | tr -d ' \n')"
if [[ "${MAGIC}" != "7f454c46" ]]; then
  echo "ERROR: Downloaded binary '${ASSET_NAME}' is not a valid Linux ELF executable."
  exit 1
fi

# Verify SHA-256 checksum when SHA256SUMS is published with the release
if [[ -n "${SUMS_URL}" ]] && command -v sha256sum >/dev/null 2>&1; then
  echo "==> Verifying SHA-256 checksum for ${ASSET_NAME}..."
  download_asset "${SUMS_URL}" "${TMP_DIR}/SHA256SUMS" ""
  EXPECTED_SHA="$(awk -v target="${ASSET_NAME}" '{
    name=$2; sub(/^\*/, "", name); sub(/^.*\//, "", name);
    if (name == target) { print tolower($1); exit }
  }' "${TMP_DIR}/SHA256SUMS")"
  ACTUAL_SHA="$(sha256sum "${TMP_DIR}/${ASSET_NAME}" | awk '{print tolower($1)}')"
  if [[ -z "${EXPECTED_SHA}" ]]; then
    echo "ERROR: ${ASSET_NAME} not found in release SHA256SUMS."
    exit 1
  fi
  if [[ "${EXPECTED_SHA}" != "${ACTUAL_SHA}" ]]; then
    echo "ERROR: SHA-256 checksum mismatch for ${ASSET_NAME}!"
    echo "       Expected: ${EXPECTED_SHA}"
    echo "       Actual:   ${ACTUAL_SHA}"
    exit 1
  fi
  echo "    SHA-256 verified: ${ACTUAL_SHA:0:16}..."
fi
chmod 0755 "${TMP_DIR}/${ASSET_NAME}"

echo "==> Downloading Pi provisioning scripts..."
download_asset "${SETUP_URL}" "${TMP_DIR}/setup-pi.sh" "scripts/setup-pi.sh"
download_asset "${ROROOT_URL}" "${TMP_DIR}/ro-rootfs.sh" "scripts/ro-rootfs.sh"
download_asset "${SERVICE_URL}" "${TMP_DIR}/sentryvault.service" "scripts/sentryvault.service"
chmod 0755 "${TMP_DIR}/setup-pi.sh" "${TMP_DIR}/ro-rootfs.sh"

echo "==> Running setup-pi.sh for SentryVault ${RELEASE_TAG}..."
bash "${TMP_DIR}/setup-pi.sh" --binary "${TMP_DIR}/${ASSET_NAME}" "${SETUP_ARGS[@]}"
