# SentryVault Setup Guide (Raspberry Pi Zero 2 W + Tesla)

## 1. Hardware Checklist
- **Raspberry Pi Zero 2 W**
- **High Endurance microSD card** (128 GB – 512 GB, e.g. SanDisk MAX Endurance or Samsung PRO Endurance)
- **Short, high-quality micro-USB DATA cable** (must support data lines, not charge-only)
  - **CRITICAL:** Plug the cable into the Pi Zero 2 W's **`USB`** port (inner port), **NOT** `PWR IN`. The `USB` port carries both Tesla data and 5V power.

---

## 2. Flash Raspberry Pi OS Lite (64-bit)
1. Open **Raspberry Pi Imager**.
2. Choose **Raspberry Pi Zero 2 W** → **Raspberry Pi OS Lite (64-bit)** (Bookworm or newer).
3. Click **Edit Settings** before writing:
   - Hostname: `sentryvault`
   - Enable SSH (password or SSH key)
   - *(Optional)* Configure your **Home Wi-Fi SSID & password** — or leave Wi-Fi blank and use SentryVault's first-boot captive portal hotspot (`SentryVault-Setup`).
4. Flash the SD card, insert it into the Pi Zero 2 W, and power it on.

### Recommended Partition Layout (For Zero-Downtime Snapshots & Sudden Power-Off Protection)
Before running the installer, shrink the root partition (`/`) to ~8 GB and create a 3rd **XFS** partition (`mkfs.xfs -m reflink=1`) covering the rest of your SD card mounted at `/data` in `/etc/fstab`.
- **XFS reflinks** unlock zero-downtime TeslaCam snapshots (so your Tesla keeps recording continuously while backups upload).
- Keeping `/data` on its own partition lets you enable **Read-Only RootFS (OverlayFS)** on `/` while `/data/bin/sentryvault`, `teslacam.img`, `music.img`, config, and sync state stay safely writable.

---

## 3. Install SentryVault on the Pi

### Option A: One-Command Installer from GitHub Releases (Recommended)
SSH into your Pi and run:

```bash
curl -fsSL https://raw.githubusercontent.com/joseal2021/SentryVault/main/scripts/install.sh | sudo bash
```

Then reboot:
```bash
sudo reboot
```

The installer detects `aarch64` vs `armv7l`, downloads the latest release binary + `SHA256SUMS` + provisioning scripts, verifies the SHA-256 checksum & ELF header, installs SentryVault and the latest official `yt-dlp` into **`/data/bin/`** (symlinked into `/usr/local/bin/` so 1-click OTA updates survive Read-Only RootFS reboots), allocates `teslacam.img` + `music.img`, enables `dwc2` USB OTG, and starts `sentryvault.service`.

*(Pass `--fs exfat` if you prefer exFAT instead of FAT32, or `--size-gb 128 --media-size-gb 32` to pick exact image sizes.)*

### Option B: Build & Deploy Manually from Windows
From this repository in PowerShell:

```powershell
# Cross-compile for Raspberry Pi Zero 2 W (64-bit ARM)
.\scripts\build.ps1 -Version v0.2.0

# Copy binary and setup scripts to the Pi
scp .\dist\sentryvault-linux-arm64 .\scripts\setup-pi.sh .\scripts\ro-rootfs.sh .\scripts\sentryvault.service pi@sentryvault.local:~/
```

Then SSH into your Pi:

```bash
ssh pi@sentryvault.local
sudo bash ~/setup-pi.sh --fs vfat
sudo reboot
```

---

## 4. First-Boot Wi-Fi Setup (Captive Portal) & Dashboard
If the Pi boots without a Wi-Fi connection:
1. Within ~30 seconds, the Pi automatically broadcasts a Wi-Fi hotspot named **`SentryVault-Setup`**.
2. Connect your phone or laptop to **`SentryVault-Setup`**—the **SentryVault Wi-Fi Setup** captive portal opens automatically (or visit `http://192.168.4.1/setup`).
3. Pick your Home Wi-Fi network from the list, enter your password, and tap **Connect to Home Wi-Fi**.
4. Reconnect your phone/laptop to your Home Wi-Fi and open **`http://sentryvault.local`** in ~15 seconds.
   - *(If the password was wrong, `SentryVault-Setup` automatically reappears after ~25 seconds so you're never locked out.)*
   - *(Once provisioned, SentryVault will **not** broadcast a hotspot while driving away from home. If you ever change routers, use **Settings → System & Wi-Fi → Open Wi-Fi Wizard**, or drop an empty file named `sentryvault-reset-wifi` onto the SD card's boot partition and reboot.)*

Once on **`http://sentryvault.local`** (toggle **Light / Dark** theme in the sidebar footer):

1. **Dashcam & Backups → Destinations → Add Destination:**
   - **Home NAS (SMB):** Enter NAS IP, share name, subfolder (e.g. `TeslaCam`), username, and password → click **Test Connection**.
   - **Linux Server (SFTP):** Enter host, port, username, password or SSH private key PEM.
   - **Google Drive:** Run `rclone authorize "drive"` on your Windows/Mac PC (it opens your browser for Google sign-in), copy the JSON token it prints, and paste it into the **OAuth Token JSON** box.
   - **S3 / Cloudflare R2 / Backblaze B2 / MinIO:** Pick the provider, enter endpoint/bucket/keys.
   - **Custom rclone:** Configure any of rclone's 70+ backends (`onedrive`, `dropbox`, `webdav`, etc.).
2. **Dashcam & Backups → 4-Cam Viewer:**
   - Play synchronized Front, Rear, Left, and Right Tesla dashcam angles directly in your browser (with automatic pure-Go MP4 `ctts` compatibility patching).
3. **Media Studio:**
   - **YouTube Music:** Search YouTube songs or paste a playlist URL to auto-grab audio with cleaned `Artist - Title` ID3v2.3 tags and embedded 600×600 square cover art.
   - **Audiobookshelf:** Connect your Audiobookshelf server, browse your visual cover shelf, and auto-grab audiobooks organized into `Author/Series/Book` folders with embedded cover art.
   - **Direct Upload & Sources:** Drag & drop `.mp3`, `.m4a`, `.m4b`, `.flac`, `.ogg`, `.wav`, or `.fseq` LightShow files, or add **Cloud/NAS Mirror**, **Navidrome/Subsonic**, or **Podcast RSS** sources.
4. **Settings → Wi-Fi & Retention → Dashboard Security (Optional):**
   - Optionally set a **Dashboard Password or 4+ digit PIN** to lock the web UI on shared home Wi-Fi (uses PBKDF2-HMAC-SHA256 + `HttpOnly` session cookies).
5. **Settings → Diagnostics & Logs:**
   - **Software Updates:** Click **Check for Updates → Install Update** for SHA-256 verified atomic 1-click OTA upgrades & automatic `systemd` restart.
   - **YouTube Media Engine (`yt-dlp`):** Click **Update yt-dlp** anytime to pull the latest official `yt-dlp` binary into `/data/bin/yt-dlp`.
   - **Diagnostics (.zip):** Click **Download Diagnostics (.zip)** to export status, logs, sync history, and automatically redacted config.

---

## 5. Enable Read-Only RootFS (Optional, Recommended)
Once everything is tested and working (and `/data` is a separate partition):

```bash
sudo bash /data/bin/ro-rootfs.sh status
sudo bash /data/bin/ro-rootfs.sh enable
sudo reboot
```

Now plug the Pi Zero 2 W into your Tesla's glovebox (or center console) USB port using its **USB data port**. Your Tesla should show the red Dashcam recording dot within ~15 seconds!

---

## 6. Local Testing on Windows (Mock Mode)
You can test the full SentryVault daemon, sync workflow, pruning, YouTube/Audiobookshelf studios, and Web UI directly on Windows without a Raspberry Pi:

```powershell
go run ./cmd/sentryvault -mock -listen :8080
```

Then open **http://localhost:8080**. SentryVault automatically seeds sample Sentry Mode events in `./devdata/mock_teslacam/` and writes mock backups to `./devdata/mock_backups/`.
