# SentryVault Setup Guide (Raspberry Pi Zero 2 W + Tesla)

## 1. Hardware Checklist
- **Raspberry Pi Zero 2 W**
- **High Endurance microSD card** (128 GB – 512 GB, e.g. SanDisk MAX Endurance or Samsung PRO Endurance)
- **Short, high-quality micro-USB DATA cable** (must carry data lines, not charge-only)
  - **CRITICAL:** Plug the cable into the Pi Zero 2 W's inner **`USB`** port — **NOT** `PWR IN`. The `USB` port carries both Tesla data and 5V power.

---

## 2. Flash Raspberry Pi OS Lite (64-bit)
1. Open **Raspberry Pi Imager**.
2. Choose **Raspberry Pi Zero 2 W** → **Raspberry Pi OS Lite (64-bit)** (Bookworm or Trixie).
3. Click **Edit Settings** before writing:
   - Hostname: `sentryvault`
   - Enable SSH (password or SSH key)
   - *(Optional)* Enter your **Home Wi-Fi SSID & password** — or leave Wi-Fi blank to use SentryVault's first-boot captive portal hotspot (`SentryVault-Setup`).
4. Flash the microSD card, insert it into the Pi Zero 2 W, and power it on.

### Recommended Partition Layout (Zero-Downtime Snapshots & Sudden Power-Off Safety)
Before running the installer, shrink the root partition (`/`) to ~8 GB and create a 3rd **XFS** partition (`mkfs.xfs -m reflink=1`) covering the remaining space, mounted at `/data` in `/etc/fstab`.
- **XFS reflinks** enable zero-downtime TeslaCam snapshots so your Tesla keeps recording while backups upload.
- Keeping `/data` on its own partition allows enabling **Read-Only RootFS (OverlayFS)** on `/` while `/data/bin/sentryvault`, `teslacam.img`, `music.img`, configuration, and sync state stay safely writable.

---

## 3. Install SentryVault on the Pi

### Option A: One-Command Installer from GitHub Releases (Recommended)
SSH into your Pi (`ssh pi@sentryvault.local`) and run:

```bash
curl -fsSL https://raw.githubusercontent.com/joseal2021/SentryVault/main/scripts/install.sh | sudo bash
```

Reboot so `dwc2` USB OTG activates:

```bash
sudo reboot
```

The installer detects `aarch64` vs `armv7l`, downloads the latest release binary + `SHA256SUMS` + provisioning scripts, verifies SHA-256 checksums and ELF headers, installs SentryVault and SHA-256 verified `yt-dlp` into **`/data/bin/`** (symlinked into `/usr/local/bin/` so 1-click OTA updates persist under Read-Only RootFS), allocates MBR-partitioned `teslacam.img` + `music.img`, enables `dwc2` USB OTG, and starts `sentryvault.service`.

*(Optional flags: `--fs exfat` to use exFAT instead of FAT32, or `--size-gb 128 --media-size-gb 32` to choose exact backing-image sizes.)*

### Verify Hardware & Setup with `sentryvault doctor`
After rebooting, run the built-in pre-flight hardware check via SSH (or from **Settings → Diagnostics & Logs → Run Pre-Flight Check** in the Web UI):

```bash
sudo sentryvault doctor
```

This checks **5V USB power & throttle flags (`0x0`)**, **CPU thermal & RAM**, **`dwc2` / ConfigFS USB OTG**, **XFS reflink snapshot support**, **MBR partition signatures** on `teslacam.img` and `music.img`, **`rclone` / `ffmpeg` / `yt-dlp`**, **OverlayFS safety**, and **Wi-Fi/backup readiness** in a single pass/fail checklist.

### Option B: Build & Deploy Manually from Windows
From this repository in PowerShell:

```powershell
.\scripts\build.ps1 -Version v0.4.17
scp .\dist\sentryvault-linux-arm64 .\scripts\setup-pi.sh .\scripts\ro-rootfs.sh .\scripts\sentryvault.service pi@sentryvault.local:~/
```

Then SSH into your Pi:

```bash
ssh pi@sentryvault.local
sudo bash ~/setup-pi.sh --fs vfat
sudo reboot
```

---

## 4. First-Boot Wi-Fi Setup & Dashboard Tour

If the Pi boots without a saved Wi-Fi network:
1. Within ~30 seconds, the Pi broadcasts **`SentryVault-Setup`**.
2. Connect your phone or laptop to **`SentryVault-Setup`** — the captive portal opens automatically (or visit `http://192.168.4.1/setup`).
3. Select your Home Wi-Fi network, enter the password, and tap **Connect to Home Wi-Fi**.
4. Reconnect to your Home Wi-Fi and open **`http://sentryvault.local`** in ~15 seconds.
   - *(If the password was wrong, `SentryVault-Setup` automatically reappears after ~25 seconds. To change routers later, use **Settings → Wi-Fi & Retention → Wi-Fi Wizard**, or drop an empty `sentryvault-reset-wifi` file onto the SD boot partition and reboot.)*

### Migrating Pre-Tested Settings from Your PC
If you configured backup destinations, alerts, MQTT, Quiet Hours, playlists, or Audiobookshelf locally in mock mode first:
1. On your PC dashboard, go to **Settings → Wi-Fi & Retention → Backup & Restore Configuration** and click **Download Backup (.json)**.
2. On your Pi (`http://sentryvault.local`), click **Restore Backup (.json)** and select that file — your entire configuration restores in one click, and queued music/audiobooks begin downloading automatically.

### Configuring Your Dashboard (`http://sentryvault.local`)
1. **Settings → Backup Destinations:** Add **Home NAS (SMB)**, **Linux Server (SFTP)**, **Google Drive** (via `rclone authorize "drive"`), **S3 / Cloudflare R2 / Backblaze B2 / MinIO**, or any **custom `rclone` backend** → click **Test Connection**.
2. **Dashcam → Viewer & Events Map:**
   - Stream synchronized **4-Camera** or **HW4 6-Camera** clips with date grouping and instant **Search** (by street, city, trigger, or custom note).
   - **Pin (`★`)** important clips to protect them permanently from auto-pruning, attach **Notes**, delete unwanted clips, or export a **Single Angle MP4**, **Full-Event Stitched MP4**, **2×2 / 6-Cam Grid MP4**, or **ZIP archive**.
   - Open the **Events Map** tab to explore every GPS-tagged event on a dark OpenStreetMap vector map with **Date Range Filtering** and clickable **Top Sentry Hotspots**.
3. **Media → YouTube Music / Audiobookshelf / Lock Chime & LightShow / Upload:**
   - Search studio-only YouTube Music or subscribe to playlists with clean ID3v2.3 tags, 600×600 cover art, and in-browser audio preview.
   - Connect **Audiobookshelf** to browse covers and sync audiobooks into Tesla-friendly `Series` or `Author` folders with chapter splitting and audio preview.
   - Trim & convert any audio into a `< 1 MB` **`LockChime.wav`**, validate `.fseq` + audio **LightShow** pairs, and manage **Boombox** clips with live upload progress bars.
4. **Settings → Wi-Fi & Retention:**
   - Set **Sync Schedule / Quiet Hours** (e.g. `22:00`–`06:00` overnight backups) and optionally pause background media grabs outside that window.
   - Set **Dashboard URL** (defaults to `http://sentryvault.local`) so Discord/Telegram/ntfy push alerts include clickable deep-links straight to the recorded clip.
   - Optionally enable **Dashboard Security (Password / PIN)** lock.
5. **Settings → Notifications:**
   - Configure **Discord**, **Telegram**, **ntfy**, or **Webhooks** with event thumbnails and direct clip links.
   - Enable **Home Assistant (MQTT Auto-Discovery)** to automatically register 13 live sensors, binary sensors, a **Sync Now** button, and an **Auto-Sync** switch in Home Assistant.
6. **Settings → Diagnostics & Logs:**
   - Run **Hardware Pre-Flight Check (Doctor)**, check **Software Updates** (1-click SHA-256 OTA upgrades), update **`yt-dlp`**, run a garage Wi-Fi **Speed Test**, or download a **Sanitized Diagnostics (.zip)**.

---

## 5. Enable Read-Only RootFS (Recommended)
Once setup is verified and `/data` is a separate partition:

```bash
sudo bash /data/bin/ro-rootfs.sh status
sudo bash /data/bin/ro-rootfs.sh enable
sudo reboot
```

Plug the Pi Zero 2 W into your Tesla's glovebox (or console) USB port using its inner **`USB`** data port. The red Dashcam recording dot should appear on your Tesla screen within ~15 seconds.

---

## 6. Local Testing on Windows / macOS / Linux (Mock Mode)
Test the entire daemon, UI, sync engine, and media studios without a Raspberry Pi:

```powershell
# Run hardware & environment pre-flight check locally
go run ./cmd/sentryvault doctor -mock

# Launch the dashboard in mock mode (seeds sample TeslaCam clips automatically)
go run ./cmd/sentryvault -mock -listen :8080

# Point the Dashcam Viewer read-only at a real TeslaCam SD card (e.g. E:\)
go run ./cmd/sentryvault -mock -teslacam E:\ -listen :8080
```
