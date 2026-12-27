# SentryVault

**SentryVault** is a lightweight, zero-CGO **Go** daemon and embedded Web Dashboard built for the **Raspberry Pi Zero 2 W** to turn a high-endurance microSD card into a self-backing-up TeslaCam / Sentry Mode USB drive.

## Features
- **Dual-LUN USB Mass Storage Emulation (`dwc2` ConfigFS):**
  - **LUN 0 (`teslacam.img`, Read-Write):** Native Tesla Dashcam & Sentry Mode recording.
  - **LUN 1 (`music.img`, Read-Only to Tesla):** Dedicated USB Media Drive for **Music, Audiobooks, Podcasts, Boombox & LightShow** with zero corruption risk from the car.
- **Filesystem Corruption Protection:** Strictly enforces exclusive access—the USB gadget is cleanly detached before Linux runs `fsck` and mounts either image for syncing, and guaranteed to re-attach via `defer` even on error.
- **Multi-Destination Dashcam Backups via `rclone`:** Supports **SMB/NAS**, **SFTP**, **Google Drive**, **S3-compatible** (AWS S3, Cloudflare R2, Backblaze B2, MinIO), and any **custom `rclone` backend** simultaneously with per-destination folder filters (`SentryClips`, `SavedClips`, `RecentClips`).
- **Music, Audiobooks & Playlist Sync:**
  - **Direct Web UI Uploads:** Drag & drop `.mp3`, `.m4a`, `.m4b`, `.flac`, `.ogg`, `.wav`, or `.fseq` files from your phone/PC into a staging queue flushed automatically to the car.
  - **Cloud / NAS Folder Mirror:** Auto-mirror a NAS, Google Drive, or S3 folder into `music.img`.
  - **Audiobookshelf:** Sync libraries, collections, or *In Progress* audiobooks into `/Audiobooks/<Author>/<Book>/`.
  - **Navidrome / Jellyfin / Subsonic:** Auto-sync playlists (with optional MP3 transcoding).
  - **Podcast RSS Feeds:** Auto-download the latest `N` episodes and prune older ones.
  - **`yt-dlp` Playlists:** Incrementally auto-download audio-only tracks from YouTube / YouTube Music / SoundCloud playlists.
- **Smart Retention & Auto-Pruning:** Automatically reclaims SD card space by age or capacity threshold while optionally refusing to delete any clip that has not been verified uploaded.
- **Push Notifications with Thumbnails:** Built-in **Discord**, **Telegram**, **ntfy**, and **Generic Webhook** alerts enriched with Tesla `event.json` metadata (reason, trigger camera, street/city) and `thumb.png`.
- **Embedded Dark-Mode Web Dashboard (`http://sentryvault.local`):** Manage Dashcam backups, upload music/audiobooks, configure sync sources & alerts, trigger manual syncs, browse synced events, and tail live logs—all in one single static binary (~15–25 MB RAM).
- **Power-Loss Resilience:** Atomic `write → fsync → rename` config/ledger persistence plus `scripts/ro-rootfs.sh` OverlayFS helper for sudden Tesla sleep power-offs.

## Quick Start

### Test Locally on Windows (Mock Mode)
```powershell
go test ./...
go run ./cmd/sentryvault -mock -listen :8080
```
Open `http://localhost:8080`.

### Cross-Compile for Raspberry Pi Zero 2 W
```powershell
.\scripts\build.ps1
```
See [docs/setup-guide.md](docs/setup-guide.md) for complete Pi flashing, provisioning, and Tesla setup instructions.
