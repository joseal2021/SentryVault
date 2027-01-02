<div align="center">

<img src="docs/banner.svg" alt="SentryVault — Dual-LUN TeslaCam Cloud Backup & In-Car Media Appliance" width="100%" />

<br />

[![Release](https://img.shields.io/github/v/release/joseal2021/SentryVault?style=flat-square&color=5266eb)](https://github.com/joseal2021/SentryVault/releases/latest)
[![Build & Test](https://github.com/joseal2021/SentryVault/actions/workflows/build.yml/badge.svg)](https://github.com/joseal2021/SentryVault/actions/workflows/build.yml)
[![Go Version](https://img.shields.io/badge/Go-1.22%2B%20(Zero%20CGO)-00ADD8?style=flat-square&logo=go&logoColor=white)](https://go.dev/)
[![Hardware](https://img.shields.io/badge/Hardware-Pi%20Zero%202%20W-C51A4A?style=flat-square&logo=raspberrypi&logoColor=white)](docs/setup-guide.md)
[![License: MIT](https://img.shields.io/github/license/joseal2021/SentryVault?style=flat-square&color=22c55e)](LICENSE)

**Turn a $15 Raspberry Pi Zero 2 W and a high-endurance microSD card into an automatic TeslaCam cloud backup drive, 6-camera dashcam & map viewer, Home Assistant MQTT hub, and in-car Music & Audiobook sync appliance.**

*Single zero-CGO Go binary · ~15–25 MB RAM · Zero external dependencies · Mobile-First Light & Dark Web Dashboard*

[Quick Install](#-quick-install-raspberry-pi-zero-2-w) · [Screenshots](#-dashboard-preview) · [Features](#-key-features) · [Architecture](#-how-it-works) · [Setup Guide](docs/setup-guide.md) · [Local Mock Mode](#-local-development--mock-mode)

</div>

---

## Why SentryVault?

Manually pulling your Tesla's USB drive to copy Sentry Mode clips or load new songs gets old fast. **SentryVault** emulates two independent USB drives over the Pi Zero 2 W's OTG port so your Tesla records Dashcam/Sentry clips and plays your music/audiobooks natively—while SentryVault automatically backs up footage and refreshes your media library the moment you park on home Wi-Fi.

---

## Dashboard Preview

<div align="center">
  <img src="docs/screenshots/dashboard-dark.png" alt="SentryVault Dashboard Overview (Dark Mode)" width="100%" />
  <p><sub><b>Dashboard Overview (Dark Mode)</b> — Unified System Status Widget, live CPU/RAM telemetry, Dual-LUN usage, and color-coded Storage Breakdown with one-tap pruning.</sub></p>
</div>

<div align="center">
  <img src="docs/screenshots/events-map-dark.png" alt="SentryVault Dark Vector All-Events Map & Top Sentry Hotspots" width="100%" />
  <p><sub><b>Dark Vector All-Events Map &amp; Top Sentry Hotspots</b> — GPU-accelerated OpenStreetMap vector streets with clustering, date-range filters, stats strip, and clickable hotspot pills.</sub></p>
</div>

<table>
<tr>
<td width="50%" align="center">
  <img src="docs/screenshots/youtube-dark.png" alt="YouTube Music Search & Auto-Grab Studio (Dark Mode)" width="100%" />
  <sub><b>YouTube Music Studio (Dark Mode)</b> — Studio-only song search with clean ID3v2.3 tags, 600×600 cover art, and in-browser track preview.</sub>
</td>
<td width="50%" align="center">
  <img src="docs/screenshots/media-light.png" alt="Audiobookshelf Auto-Grab Studio (Light Mode)" width="100%" />
  <sub><b>Audiobookshelf Studio (Light Mode)</b> — Visual cover shelf with automatic In-Progress &amp; Collection sync into Series/Author folders.</sub>
</td>
</tr>
</table>

---

## Key Features

<table>
<tr>
<td width="50%" valign="top">

### Dashcam, Backup & Smart Home
- **Dual-LUN USB Mass Storage (`dwc2` ConfigFS):** Exposes `TESLACAM` (Read-Write) on LUN 0 and `TESLAMEDIA` (Read-Only to Tesla) on LUN 1 simultaneously.
- **Zero-Downtime XFS Reflink Snapshots:** Takes instant copy-on-write snapshots on XFS `/data` partitions so your Tesla keeps recording while backups upload.
- **Pin ("Keep Forever"), Delete & Storage Breakdown:** Pin important clips so retention pruning never touches them, safely delete unwanted clips from the viewer, and inspect exact SD usage across Sentry, Saved, Recent, Music, and Audiobooks with one-tap uploaded clip pruning.
- **Sync Schedule / Quiet Hours:** Restrict automatic cloud backups (and optionally background music/audiobook downloads) to an overnight window (e.g. `22:00`–`06:00`) while **Sync Now** always runs immediately.
- **Home Assistant MQTT Auto-Discovery:** Built-in zero-dependency MQTT 3.1.1 client (TCP/TLS + LWT) auto-registers 13 Home Assistant entities (`Sync Phase`, `CPU/RAM/SD/TeslaCam`, `Last Sentry Event`, `USB Attached`, `Home Wi-Fi`, `Power Warning`, `Sync Now` button, and `Auto-Sync` switch).
- **Corruption, USB Cable & SD Card Health Monitor + `sentryvault doctor`:** Monitors Linux `file-storage` write-idle state, Pi `get_throttled` under-voltage & thermal flags (catches weak Tesla USB cables), `fsck` repair counters, atomic state persistence, Read-Only RootFS (`ro-rootfs.sh`), and a 1-command **`sudo sentryvault doctor`** pre-flight hardware check (also runnable from the Web UI).
- **Multi-Destination `rclone` Engine:** Back up to **SMB/NAS**, **SFTP**, **Google Drive**, **S3 / R2 / B2 / MinIO**, or any **custom `rclone` backend** simultaneously with per-destination folder filters (`SentryClips`, `SavedClips`, `RecentClips`).

</td>
<td width="50%" valign="top">

### Media Studios, Viewer, Map & Appliance UX
- **Mobile-First 4-Cam & HW4 6-Cam Viewer, Search, Notes & Full-Event Stitching:** Date-grouped clip browser with instant search (street, city, trigger, or custom clip notes), Tesla's `thumb.png` previews, synchronized multi-camera playback (pure-Go MP4 `ctts` patching), deep-linked push alerts (`/?clip=...`), and 1-click export as a **single angle MP4**, **Full-Event Stitched MP4** (instant `ffmpeg` stream-copy), **2×2 / 6-Cam Grid MP4**, or **ZIP bundle**.
- **Interactive Dark Vector All-Events Map & Hotspots:** Plots every GPS-tagged Sentry & Saved clip on a GPU-accelerated Tesla-style dark OpenStreetMap vector map (MapLibre GL + OpenFreeMap, zero building clutter) with **Date Range Filtering** (`Today`, `7d`, `30d`, `All`) and clickable **Top Sentry Hotspots**.
- **YouTube Music & Audiobookshelf Auto-Grab Studios:** Search studio-only music or subscribe to YouTube playlists with clean `Artist`/`Title` ID3v2.3 tags + 600×600 cover art + in-browser audio preview, and browse/sync Audiobookshelf books into `Series` / `Author` folders with Tesla-safe M4A transcoding and embedded covers.
- **Tesla Lock Chime, Boombox & LightShow Studio:** Drop any audio file to auto-trim & convert into a Tesla-compliant `< 1 MB` **`LockChime.wav`**, validate `.fseq` + audio LightShow pairs, and manage up to 5 Boombox clips — all with live upload progress bars (`%`, `MB/s`, ETA, Cancel).
- **First-Boot Wi-Fi Captive Portal, Security & Backup/Restore:** Broadcasts `SentryVault-Setup` on first boot (with rollback + `brcmfmac` watchdog), optional **Dashboard Password / PIN** lock (PBKDF2-HMAC-SHA256 + rate-limiting + CSRF protection), 1-click **Config Backup & Restore**, and **Sanitized Diagnostic ZIP** export.
- **SHA-256 Verified 1-Click OTA & `yt-dlp` Updates:** Updates both SentryVault and `/data/bin/yt-dlp` atomically from GitHub Releases with fail-closed SHA-256 verification right inside **Settings → Diagnostics & Logs** (persists even under Read-Only RootFS).

</td>
</tr>
</table>

---

## How It Works

```mermaid
flowchart LR
    subgraph Car["Tesla Vehicle"]
        MCU["Tesla MCU<br/>Dashcam & USB Media"]
    end

    subgraph Pi["Raspberry Pi Zero 2 W (SentryVault)"]
        OTG["dwc2 ConfigFS<br/>Dual-LUN USB OTG"]
        LUN0["LUN 0: teslacam.img<br/>(Read-Write)"]
        LUN1["LUN 1: music.img<br/>(Read-Only to Car)"]
        SNAP["Zero-Downtime<br/>XFS Snapshot"]
        UI["Mercury Web UI<br/>Light & Dark (:80)"]
    end

    subgraph Home["Home Wi-Fi & Cloud"]
        CLOUD["NAS / SMB · SFTP<br/>Google Drive · S3 / R2 / B2"]
        MEDIA["YouTube Music · Audiobookshelf<br/>Subsonic · Podcasts"]
        ALERT["Discord · Telegram<br/>ntfy · Webhook"]
    end

    MCU <-->|"USB Data Cable<br/>(Pi USB Port)"| OTG
    OTG --> LUN0
    OTG --> LUN1
    LUN0 --> SNAP
    SNAP -->|"rclone sync"| CLOUD
    SNAP -->|"event.json + thumb.png"| ALERT
    MEDIA -->|"Auto-Grab + Clean ID3 + Covers"| LUN1
    UI -.->|"http://sentryvault.local"| Pi
```

---

## Supported Integrations

| Category | Supported Backends / Sources |
| :--- | :--- |
| **Dashcam Backup Destinations** | Home NAS (SMB/CIFS), Linux Server (SFTP), Google Drive, AWS S3, Cloudflare R2, Backblaze B2, MinIO, any custom `rclone` backend (70+ providers) |
| **Media & Audio Sources** | YouTube Music Search & Playlists (`yt-dlp`), Audiobookshelf, Navidrome / Jellyfin / Subsonic, Podcast RSS Feeds, Cloud/NAS Folder Mirror, Direct Browser Drag-and-Drop |
| **Push Notifications & Smart Home** | Discord (with `thumb.png` snapshot & `event.json` location/camera metadata), Telegram, ntfy, Generic JSON Webhooks, **Home Assistant MQTT Auto-Discovery** (13 live entities + remote commands) |

---

## Quick Install (Raspberry Pi Zero 2 W)

> [!IMPORTANT]
> When plugging the Pi Zero 2 W into your Tesla, use a **short micro-USB DATA cable** connected to the Pi's inner **`USB`** port — **not** `PWR IN`.

1. Flash **Raspberry Pi OS Lite (64-bit)** (Bookworm or Trixie) to a high-endurance microSD card using **Raspberry Pi Imager** (enable SSH, enter your home Wi-Fi, and set hostname `sentryvault`).
2. SSH into your Pi (`ssh pi@sentryvault.local`) and run the one-command installer:

```bash
curl -fsSL https://raw.githubusercontent.com/joseal2021/SentryVault/main/scripts/install.sh | sudo bash
```

3. Reboot the Pi and run the hardware pre-flight check:

```bash
sudo reboot
# After reboot:
sudo sentryvault doctor
```

4. Open **`http://sentryvault.local`** on your home Wi-Fi (or connect to the **`SentryVault-Setup`** Wi-Fi hotspot if you skipped Wi-Fi during flashing).

> [!TIP]
> For maximum SD card longevity and zero-downtime snapshots, place `/data` on a dedicated XFS partition (`mkfs.xfs -m reflink=1`) and enable Read-Only RootFS after setup with `sudo bash /data/bin/ro-rootfs.sh enable`. OTA updates install to `/data/bin/sentryvault` so they persist across reboots even with Read-Only RootFS enabled.

See the complete step-by-step hardware, partitioning, and Tesla setup walkthrough in **[docs/setup-guide.md](docs/setup-guide.md)**.

---

## 1-Click Over-The-Air (OTA) & Media Engine Updates

Once installed, you never need to re-flash or manually copy binaries again:
1. Open **`http://sentryvault.local`** → **Settings → Diagnostics & Logs**.
2. Click **Check for Updates → Install Update** — SentryVault downloads the matching `arm64`/`armv7` release binary, verifies its **ELF header + SHA-256 checksum** against `SHA256SUMS`, atomically swaps `/data/bin/sentryvault` (keeping `.bak`), and cleanly restarts via `systemd`.
3. Click **Update yt-dlp** anytime YouTube changes its API — downloads the latest official `yt-dlp` release binary with `SHA2-256SUMS` verification directly into persistent `/data/bin/yt-dlp`.
4. Need to debug an issue? Click **Download Diagnostics (.zip)** to export status, logs, sync history, and redacted config (all passwords, tokens, and API keys stripped automatically).

---

## Local Development & Mock Mode

You can run and test the entire SentryVault daemon, Mercury Light/Dark UI, sync engine, pruner, and media studios locally on **Windows, macOS, or Linux** without a Raspberry Pi:

```bash
# Run the full unit test suite (pure Go stdlib, zero third-party deps)
go test ./...

# Launch the dashboard in local mock mode (seeds sample TeslaCam clips automatically)
go run ./cmd/sentryvault -mock -listen :8080
```

Then open **`http://localhost:8080`**.

<details>
<summary><strong>Cross-Compile & Project Structure</strong></summary>

### Cross-Compile Binaries (PowerShell)
```powershell
# Build Raspberry Pi Zero 2 W (ARM64), ARMv7, and Windows AMD64 binaries
.\scripts\build.ps1 -All -Version v0.2.0
```

### Repository Layout
```text
cmd/sentryvault/       Entrypoint, flags, lifecycle & version stamping
internal/
  config/              Atomic config store & credential redaction
  doctor/              Pi Zero 2 W hardware, USB OTG, XFS, MBR & tool pre-flight checks
  gadget/              Linux ConfigFS Dual-LUN USB Mass Storage controller
  media/               YouTube Studio, Audiobookshelf Studio, ID3/cover tagger, MP4 ctts patcher
  mqtt/                Pure-Go MQTT 3.1.1 client & Home Assistant auto-discovery bridge
  notify/              Discord, Telegram, ntfy & Webhook notifications
  state/               Crash-safe upload ledger & sync history
  storage/             Loopback MBR mounting, write-idle monitor, XFS reflink snapshots
  syncer/              Orchestration engine & smart retention pruner
  system/              Pi Zero 2 W VM tuning, CPU temp/UDC telemetry, ACT LED status
  updater/             GitHub Releases checker & atomic binary self-updater
  uploader/            rclone multi-destination backend generator & progress parser
  web/                 Embedded Mercury Light/Dark SPA, Captive Portal & REST API
  wifi/                First-boot AP hotspot, captive portal & brcmfmac watchdog
scripts/               install.sh, setup-pi.sh, ro-rootfs.sh, sentryvault.service, build.ps1
docs/                  setup-guide.md & visual assets
```

</details>

---

## License

Released under the [MIT License](LICENSE).
