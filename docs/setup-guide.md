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
   - Configure your **Home Wi-Fi SSID & password**
4. Flash the SD card, insert it into the Pi Zero 2 W, and power it on.

### Recommended Partition Layout (For Sudden Power-Off Protection)
Before running `setup-pi.sh`, shrink the root partition (`/`) to ~8 GB and create a 3rd `ext4` partition covering the rest of your SD card mounted at `/data` in `/etc/fstab`. That lets you enable **Read-Only RootFS (OverlayFS)** on `/` while `/data` stores `teslacam.img`, config, and sync state safely.

---

## 3. Build & Deploy from Windows
From this repository in PowerShell:

```powershell
# Cross-compile for Raspberry Pi Zero 2 W (64-bit ARM)
.\scripts\build.ps1

# Copy binary and setup scripts to the Pi
scp .\dist\sentryvault-linux-arm64 .\scripts\setup-pi.sh .\scripts\ro-rootfs.sh .\scripts\sentryvault.service pi@sentryvault.local:~/
```

Then SSH into your Pi and run the setup script:

```bash
ssh pi@sentryvault.local
sudo bash ~/setup-pi.sh --fs exfat
sudo reboot
```

*(Use `--fs vfat` if you prefer FAT32 instead of exFAT, or `--size-gb 128` to pick an exact image size.)*

---

## 4. First-Boot Wi-Fi Setup (Captive Portal) & Configuration
If the Pi boots without a Wi-Fi connection (or if you didn't pre-configure Wi-Fi in Raspberry Pi Imager):
1. Within ~30 seconds, the Pi automatically broadcasts a Wi-Fi hotspot named **`SentryVault-Setup`**.
2. Connect your phone or laptop to **`SentryVault-Setup`**—the **SentryVault Wi-Fi Setup** captive portal opens automatically (or visit `http://192.168.4.1/setup`).
3. Pick your Home Wi-Fi network from the list, enter your password, and tap **Connect to Home Wi-Fi**.
4. Reconnect your phone/laptop to your Home Wi-Fi and open **`http://sentryvault.local`** in ~15 seconds.
   - *(If the password was wrong, `SentryVault-Setup` automatically reappears after ~25 seconds so you're never locked out.)*
   - *(Once provisioned, SentryVault will **not** broadcast a hotspot while driving away from home. If you ever change routers, either use **Settings & Alerts → Open Wi-Fi Wizard**, or drop an empty file named `sentryvault-reset-wifi` onto the SD card's boot partition and reboot.)*

Once on **`http://sentryvault.local`**:

1. **Destinations tab → Add Destination:**
   - **Home NAS (SMB):** Enter NAS IP, share name, subfolder (e.g. `TeslaCam`), username, and password → click **Test Connection**.
   - **Linux Server (SFTP):** Enter host, port, username, password or SSH private key PEM.
   - **Google Drive:** Run `rclone authorize "drive"` on your Windows/Mac PC (it opens your browser for Google sign-in), copy the JSON token it prints, and paste it into the **OAuth Token JSON** box.
   - **S3 / Cloudflare R2 / Backblaze B2 / MinIO:** Pick the provider, enter endpoint/bucket/keys.
   - **Custom rclone:** Configure any of rclone's 70+ backends (`onedrive`, `dropbox`, `webdav`, etc.).
2. **Music & Books tab (Dual-LUN `music.img`):**
   - Upload DRM-free `.mp3`, `.m4a`, `.m4b`, `.flac`, `.ogg`, `.wav`, or `.fseq` LightShow files straight from your phone/PC, or add automatic sync sources (**Cloud/NAS Mirror**, **Audiobookshelf**, **Navidrome/Subsonic**, **Podcast RSS**, or **`yt-dlp` playlists**).
3. **Settings & Alerts tab:**
   - Verify your **Home Wi-Fi SSID(s)**.
   - Set **Auto-Pruning** thresholds (default: delete uploaded clips older than 30 days or above 80% full, and **never delete un-uploaded clips**).
   - Add **Discord**, **Telegram**, **ntfy**, or **Generic Webhook** alerts and click **Send Test**.

---

## 5. Enable Read-Only RootFS (Optional, Recommended)
Once everything is tested and working (and `/data` is a separate partition):

```bash
sudo bash ~/ro-rootfs.sh status
sudo bash ~/ro-rootfs.sh enable
sudo reboot
```

Now plug the Pi Zero 2 W into your Tesla's glovebox (or center console) USB port using its **USB data port**. Your Tesla should show the red Dashcam recording dot within ~15 seconds!

---

## 6. Local Testing on Windows (Mock Mode)
You can test the full SentryVault daemon, sync workflow, pruning, and Web UI directly on Windows without a Raspberry Pi:

```powershell
go run ./cmd/sentryvault -mock -listen :8080
```

Then open **http://localhost:8080**. SentryVault will automatically seed a sample Sentry Mode event in `./devdata/mock_teslacam/` and write mock backups to `./devdata/mock_backups/`.
