# SentryVault

**SentryVault** is a lightweight, zero-CGO **Go** daemon and embedded Web Dashboard built for the **Raspberry Pi Zero 2 W** to turn a high-endurance microSD card into a self-backing-up TeslaCam / Sentry Mode & In-Car Media USB drive.

## Features
- **Dual-LUN USB Mass Storage Emulation (`dwc2` ConfigFS):**
  - **LUN 0 (`teslacam.img`, Read-Write):** Native Tesla Dashcam & Sentry Mode recording.
  - **LUN 1 (`music.img`, Read-Only to Tesla):** Dedicated USB Media Drive for **Music, Audiobooks, Podcasts, Boombox & LightShow** with zero corruption risk from the car.
- **Zero-Downtime XFS Reflink Snapshots & Corruption Protection:** Supports instant copy-on-write XFS snapshots (so Tesla keeps recording uninterrupted during uploads) alongside write-idle detection (`file-storage` I/O monitoring), `fsck`, and guaranteed USB re-attach.
- **Multi-Destination Dashcam Backups via `rclone`:** Supports **SMB/NAS**, **SFTP**, **Google Drive**, **S3-compatible** (AWS S3, Cloudflare R2, Backblaze B2, MinIO), and any **custom `rclone` backend** simultaneously with per-destination folder filters (`SentryClips`, `SavedClips`, `RecentClips`).
- **4-Camera Synced Dashcam Viewer:** Stream synchronized Front, Rear, Left, and Right Tesla camera angles straight in the browser with automatic pure-Go MP4 `ctts` atom patching.
- **YouTube Music Search & Auto-Grab Studio:** Search songs or subscribe to YouTube playlists directly from the dashboard; automatically cleans noisy YouTube titles into proper `Artist` / `Title` ID3v2.3 tags and embeds 600×600 square album artwork for Tesla's media player.
- **Audiobookshelf Auto-Grab Studio:** Browse your Audiobookshelf library on a visual cover shelf and auto-grab books organized into `Author/Series/Book` folders with embedded covers—plus support for **Direct Drag-and-Drop Uploads**, **Cloud/NAS Mirror**, **Navidrome/Subsonic**, and **Podcast RSS Feeds**.
- **First-Boot Wi-Fi Hotspot & Captive Portal:** Broadcasts `SentryVault-Setup` on first boot (with automatic rollback on bad credentials and `brcmfmac` Wi-Fi watchdog recovery).
- **1-Click OTA Self-Updater (GitHub Releases):** Check for new releases and atomically upgrade `/data/bin/sentryvault` directly from **Settings → Diagnostics & Logs** (persists even under Read-Only RootFS, with optional read-only PAT support for private repos).
- **Mercury Light & Dark App Shell UI (`http://sentryvault.local`):** Single static binary (~15–25 MB RAM) with embedded Light/Dark dashboard, live telemetry, Wi-Fi speed test, notifications (**Discord** with `thumb.png`, **Telegram**, **ntfy**, **Webhook**), and live log tailing.
- **Power-Loss Resilience:** Atomic `write → fsync → rename` config/ledger persistence plus `scripts/ro-rootfs.sh` OverlayFS helper for sudden Tesla sleep power-offs.

## Quick Start

### One-Command Raspberry Pi Install
```bash
curl -fsSL https://raw.githubusercontent.com/joseal2021/SentryVault/main/scripts/install.sh | sudo bash
```
*(For private repos, pass `GITHUB_TOKEN` — see [docs/setup-guide.md](docs/setup-guide.md).)*

### Test Locally on Windows (Mock Mode)
```powershell
go test ./...
go run ./cmd/sentryvault -mock -listen :8080
```
Open `http://localhost:8080`.

### Cross-Compile for Raspberry Pi Zero 2 W
```powershell
.\scripts\build.ps1 -All -Version v0.2.0
```
See [docs/setup-guide.md](docs/setup-guide.md) for complete Pi flashing, provisioning, Read-Only RootFS, and Tesla setup instructions.
