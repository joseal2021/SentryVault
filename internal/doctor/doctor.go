package doctor

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"sentryvault/internal/config"
	"sentryvault/internal/storage"
	"sentryvault/internal/system"
)

type Status string

const (
	StatusPass Status = "pass"
	StatusWarn Status = "warn"
	StatusFail Status = "fail"
)

type Check struct {
	ID       string `json:"id"`
	Category string `json:"category"`
	Name     string `json:"name"`
	Status   Status `json:"status"`
	Detail   string `json:"detail"`
	Hint     string `json:"hint,omitempty"`
}

type Report struct {
	Version   string    `json:"version"`
	OS        string    `json:"os"`
	Arch      string    `json:"arch"`
	MockMode  bool      `json:"mock_mode"`
	CheckedAt time.Time `json:"checked_at"`
	PassCount int       `json:"pass_count"`
	WarnCount int       `json:"warn_count"`
	FailCount int       `json:"fail_count"`
	Healthy   bool      `json:"healthy"`
	Checks    []Check   `json:"checks"`
}

// Run executes a comprehensive hardware, USB OTG, storage, tool, and configuration
// pre-flight audit for Raspberry Pi Zero 2 W (and local mock installations).
func Run(ctx context.Context, cfg config.Config, version string) Report {
	if version == "" {
		version = "dev"
	}
	rep := Report{
		Version:   version,
		OS:        runtime.GOOS,
		Arch:      runtime.GOARCH,
		MockMode:  cfg.Device.MockMode,
		CheckedAt: time.Now().UTC(),
		Checks:    []Check{},
	}

	add := func(c Check) {
		rep.Checks = append(rep.Checks, c)
		switch c.Status {
		case StatusPass:
			rep.PassCount++
		case StatusWarn:
			rep.WarnCount++
		case StatusFail:
			rep.FailCount++
		}
	}

	// 1. Hardware Power & Thermal
	tel := system.ReadTelemetry(cfg.Device.MockMode)
	add(checkPower(tel))
	add(checkThermal(tel))

	// 2. USB OTG / ConfigFS
	add(checkUSBGadget(cfg))

	// 3. Data Directory, Free Space & XFS Reflink Snapshots
	add(checkDataDir(cfg))
	add(checkSnapshots(ctx, cfg))

	// 4. Dual-LUN Backing Images & MBR Partition Tables
	add(checkBackingImage("teslacam_img", "TeslaCam Image (LUN 0)", cfg.Device.MockMode, cfg.Storage.ImagePath, cfg.Storage.MockMediaDir, true))
	if cfg.Media.Enabled {
		add(checkBackingImage("media_img", "Media Image (LUN 1)", cfg.Device.MockMode, cfg.Media.ImagePath, cfg.Media.MockMediaDir, false))
	}

	// 5. Required External CLI Engines
	add(checkTool("tool_rclone", "rclone Backup Engine", cfg.Sync.RcloneBinary, "", "Install via: sudo apt-get install -y rclone"))
	add(checkTool("tool_ffmpeg", "ffmpeg Audio/Video Engine", cfg.Media.FFmpegBinary, "", "Install via: sudo apt-get install -y ffmpeg"))
	add(checkTool("tool_ytdlp", "yt-dlp Music Engine", cfg.Media.YtDlpBinary, filepath.Join(cfg.Device.DataDir, "bin", "yt-dlp"), "Click Settings -> Diagnostics -> Update yt-dlp"))

	// 6. OverlayFS / Read-Only RootFS status (Linux only)
	if !cfg.Device.MockMode && runtime.GOOS == "linux" {
		add(checkOverlayFS(cfg.Device.DataDir))
	}

	// 7. Configuration Readiness
	add(checkConfigReadiness(cfg))

	rep.Healthy = rep.FailCount == 0
	return rep
}

func checkPower(tel system.Telemetry) Check {
	c := Check{ID: "power", Category: "Hardware", Name: "5V USB Power & Cable"}
	switch {
	case tel.UnderVoltageNow:
		c.Status = StatusFail
		c.Detail = fmt.Sprintf("Active under-voltage detected (flags %s)", tel.ThrottleHex)
		c.Hint = "Replace the micro-USB cable with a shorter, thicker data cable or use a higher-current Tesla USB port."
	case tel.UnderVoltageOccurred:
		c.Status = StatusWarn
		c.Detail = fmt.Sprintf("Past power dip recorded since boot (flags %s)", tel.ThrottleHex)
		c.Hint = "Monitor voltage stability under heavy Wi-Fi upload; consider a shorter 22AWG micro-USB data cable."
	default:
		hex := tel.ThrottleHex
		if hex == "" {
			hex = "0x0"
		}
		c.Status = StatusPass
		c.Detail = fmt.Sprintf("Stable 5V supply (flags %s)", hex)
	}
	return c
}

func checkThermal(tel system.Telemetry) Check {
	c := Check{ID: "thermal", Category: "Hardware", Name: "CPU Thermal & Memory"}
	memDetail := ""
	if tel.RAMTotalMB > 0 {
		memDetail = fmt.Sprintf(" · RAM %.0f/%.0f MB (%.0f%%)", tel.RAMUsedMB, tel.RAMTotalMB, tel.RAMUsedPct)
	}
	switch {
	case tel.ThrottledNow || tel.CPUTempC >= 80:
		c.Status = StatusFail
		c.Detail = fmt.Sprintf("%.1f°C (throttling active)%s", tel.CPUTempC, memDetail)
		c.Hint = "Improve glovebox airflow or attach a small low-profile aluminum heatsink to the Pi Zero 2 W SoC."
	case tel.SoftTempLimitNow || tel.CPUTempC >= 70:
		c.Status = StatusWarn
		c.Detail = fmt.Sprintf("%.1f°C (warm)%s", tel.CPUTempC, memDetail)
		c.Hint = "Normal inside a sun-baked glovebox; consider a small heatsink if temps stay above 75°C."
	default:
		c.Status = StatusPass
		c.Detail = fmt.Sprintf("%.1f°C · CPU %.0f%%%s", tel.CPUTempC, tel.CPUUsagePct, memDetail)
	}
	return c
}

func checkUSBGadget(cfg config.Config) Check {
	c := Check{ID: "usb_otg", Category: "USB OTG", Name: "dwc2 & ConfigFS Dual-LUN"}
	if cfg.Device.MockMode || runtime.GOOS != "linux" {
		c.Status = StatusPass
		c.Detail = "Mock Dual-LUN USB gadget active (non-Linux/mock mode)"
		return c
	}
	udcs, _ := os.ReadDir("/sys/class/udc")
	_, cfgfsErr := os.Stat("/sys/kernel/config/usb_gadget")
	_, dwc2Err := os.Stat("/sys/module/dwc2")

	if len(udcs) == 0 {
		c.Status = StatusFail
		c.Detail = "No USB Device Controller found in /sys/class/udc"
		c.Hint = "Ensure dtoverlay=dwc2,dr_mode=peripheral is under [all] in /boot/firmware/config.txt, reboot, and plug into the inner USB port (not PWR IN)."
		return c
	}
	if cfgfsErr != nil {
		c.Status = StatusFail
		c.Detail = fmt.Sprintf("UDC %s found, but /sys/kernel/config/usb_gadget is missing", udcs[0].Name())
		c.Hint = "Load libcomposite (sudo modprobe libcomposite) and ensure configfs is mounted."
		return c
	}
	stateRaw, _ := os.ReadFile(filepath.Join("/sys/class/udc", udcs[0].Name(), "state"))
	udcState := strings.TrimSpace(string(stateRaw))
	if udcState == "" {
		udcState = "ready"
	}
	if dwc2Err != nil {
		c.Status = StatusWarn
		c.Detail = fmt.Sprintf("UDC %s (%s) active, dwc2 module not visible in /sys/module", udcs[0].Name(), udcState)
		return c
	}
	c.Status = StatusPass
	c.Detail = fmt.Sprintf("UDC %s active (link: %s), ConfigFS ready", udcs[0].Name(), udcState)
	return c
}

func checkDataDir(cfg config.Config) Check {
	c := Check{ID: "data_dir", Category: "Storage", Name: "Writable Data Partition"}
	dir := cfg.Device.DataDir
	if dir == "" {
		dir = "/data"
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		c.Status = StatusFail
		c.Detail = fmt.Sprintf("%s is not accessible: %v", dir, err)
		return c
	}
	tmp, err := os.CreateTemp(dir, ".doctor-probe-*")
	if err != nil {
		c.Status = StatusFail
		c.Detail = fmt.Sprintf("%s is not writable: %v", dir, err)
		c.Hint = "Check partition mount options and permissions."
		return c
	}
	tmpName := tmp.Name()
	_ = tmp.Close()
	_ = os.Remove(tmpName)

	usage, err := storage.GetDiskUsage(dir)
	if err != nil || usage.TotalBytes == 0 {
		c.Status = StatusPass
		c.Detail = fmt.Sprintf("%s is writable", dir)
		return c
	}
	freeGB := float64(usage.FreeBytes) / (1024 * 1024 * 1024)
	totGB := float64(usage.TotalBytes) / (1024 * 1024 * 1024)
	c.Detail = fmt.Sprintf("%s writable · %.1f GB free / %.1f GB (%.1f%% used)", dir, freeGB, totGB, usage.UsedPercent)
	switch {
	case usage.UsedPercent >= 95:
		c.Status = StatusFail
		c.Hint = "Critically low space on data partition — prune clips or expand storage."
	case usage.UsedPercent >= 85:
		c.Status = StatusWarn
		c.Hint = "Consider lowering Retention Max Disk Usage (%) or pruning uploaded clips."
	default:
		c.Status = StatusPass
	}
	return c
}

func checkSnapshots(ctx context.Context, cfg config.Config) Check {
	c := Check{ID: "snapshots", Category: "Storage", Name: "Zero-Downtime XFS Reflink Snapshots"}
	if cfg.Device.MockMode || runtime.GOOS != "linux" {
		c.Status = StatusPass
		c.Detail = "Mock live viewer enabled (XFS reflink checked on Pi hardware)"
		return c
	}
	sm := storage.NewSnapshotManager(cfg.Device.DataDir, "/mnt/teslacam-snap", cfg.Storage.Filesystem)
	if sm.SupportsReflink(ctx, cfg.Storage.ImagePath) {
		c.Status = StatusPass
		c.Detail = "XFS/Btrfs reflink supported — Tesla records continuously during uploads"
		return c
	}
	c.Status = StatusWarn
	c.Detail = "Reflink not supported on data partition (falling back to exclusive USB detach during sync)"
	c.Hint = "Format the /data partition as XFS (mkfs.xfs -m reflink=1) for zero-downtime live snapshots."
	return c
}

func checkBackingImage(id, name string, mockMode bool, imgPath, mockDir string, isTeslaCam bool) Check {
	c := Check{ID: id, Category: "Storage", Name: name}
	if mockMode {
		target := mockDir
		if isTeslaCam && target != "" {
			target = filepath.Join(target, "TeslaCam")
		}
		if st, err := os.Stat(target); err == nil && st.IsDir() {
			c.Status = StatusPass
			c.Detail = fmt.Sprintf("Mock folder ready (%s)", target)
		} else {
			c.Status = StatusWarn
			c.Detail = fmt.Sprintf("Mock folder not initialized yet (%s)", target)
		}
		return c
	}

	st, err := os.Stat(imgPath)
	if err != nil {
		c.Status = StatusFail
		c.Detail = fmt.Sprintf("Missing backing image: %s", imgPath)
		c.Hint = "Re-run setup-pi.sh to allocate and format the MBR-partitioned backing image."
		return c
	}
	sizeGB := float64(st.Size()) / (1024 * 1024 * 1024)
	if !hasValidMBRSignature(imgPath) {
		c.Status = StatusWarn
		c.Detail = fmt.Sprintf("%.1f GB image found (%s), missing standard 0x55AA MBR signature", sizeGB, imgPath)
		c.Hint = "Tesla prefers MBR-partitioned FAT32/exFAT images created by setup-pi.sh."
		return c
	}
	c.Status = StatusPass
	c.Detail = fmt.Sprintf("%.1f GB MBR-partitioned image valid (%s)", sizeGB, imgPath)
	return c
}

func hasValidMBRSignature(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, 512)
	n, err := f.ReadAt(buf, 0)
	return err == nil && n == 512 && buf[510] == 0x55 && buf[511] == 0xAA
}

func checkTool(id, name, configuredBin, fallbackPath, hint string) Check {
	c := Check{ID: id, Category: "Tools", Name: name}
	bin := strings.TrimSpace(configuredBin)
	if bin == "" {
		bin = strings.TrimPrefix(id, "tool_")
	}
	if p, err := exec.LookPath(bin); err == nil {
		c.Status = StatusPass
		c.Detail = fmt.Sprintf("Found at %s", p)
		return c
	}
	if fallbackPath != "" {
		if st, err := os.Stat(fallbackPath); err == nil && !st.IsDir() {
			c.Status = StatusPass
			c.Detail = fmt.Sprintf("Found at %s", fallbackPath)
			return c
		}
	}
	c.Status = StatusWarn
	c.Detail = fmt.Sprintf("%q not found in PATH", bin)
	c.Hint = hint
	return c
}

func checkOverlayFS(dataDir string) Check {
	c := Check{ID: "ro_rootfs", Category: "Hardware", Name: "Read-Only RootFS (OverlayFS)"}
	raw, err := os.ReadFile("/proc/mounts")
	if err != nil {
		c.Status = StatusWarn
		c.Detail = "Could not inspect /proc/mounts"
		return c
	}
	mounts := string(raw)
	roRoot := strings.Contains(mounts, " / overlay ")
	sepData := strings.Contains(mounts, " "+filepath.Clean(dataDir)+" ")
	switch {
	case roRoot && sepData:
		c.Status = StatusPass
		c.Detail = fmt.Sprintf("OverlayFS active on / with dedicated %s mount (power-cut safe)", dataDir)
	case roRoot && !sepData:
		c.Status = StatusFail
		c.Detail = fmt.Sprintf("OverlayFS is active on /, but %s is NOT a separate mount!", dataDir)
		c.Hint = "Disable OverlayFS until /data is mounted on its own partition, or config/clips will vanish on reboot."
	case sepData:
		c.Status = StatusWarn
		c.Detail = fmt.Sprintf("RootFS is currently read-write (dedicated %s mount detected)", dataDir)
		c.Hint = "Once setup is complete, run: sudo bash /data/bin/ro-rootfs.sh enable"
	default:
		c.Status = StatusWarn
		c.Detail = "RootFS is read-write and /data shares the root partition"
		c.Hint = "Optional: put /data on a separate XFS partition before enabling Read-Only RootFS."
	}
	return c
}

func checkConfigReadiness(cfg config.Config) Check {
	c := Check{ID: "config", Category: "Network", Name: "Wi-Fi & Sync Configuration"}
	enabledDests := 0
	for _, d := range cfg.Destinations {
		if d.Enabled {
			enabledDests++
		}
	}
	enabledMedia := 0
	for _, m := range cfg.Media.Sources {
		if m.Enabled {
			enabledMedia++
		}
	}
	ssidCount := len(cfg.WiFi.HomeSSIDs)
	var parts []string
	parts = append(parts, fmt.Sprintf("%d home SSID(s)", ssidCount))
	parts = append(parts, fmt.Sprintf("%d backup destination(s)", enabledDests))
	if cfg.MQTT.Enabled {
		parts = append(parts, "HA MQTT on")
	}
	if cfg.Sync.ScheduleEnabled {
		parts = append(parts, "Quiet hours "+cfg.Sync.WindowLabel())
	}
	c.Detail = strings.Join(parts, " · ")

	if enabledDests == 0 && enabledMedia == 0 {
		c.Status = StatusWarn
		c.Hint = "Add at least one Backup Destination under Settings -> Backup Destinations (or queue Music/Audiobooks)."
		return c
	}
	c.Status = StatusPass
	return c
}

// FormatCLI renders a clean, human-readable terminal checklist for `sentryvault doctor`.
func FormatCLI(r Report) string {
	var b strings.Builder
	fmt.Fprintf(&b, "SentryVault Doctor (%s · %s/%s · mock=%v)\n", r.Version, r.OS, r.Arch, r.MockMode)
	fmt.Fprintf(&b, "%s\n", strings.Repeat("=", 66))
	for _, c := range r.Checks {
		badge := "[PASS]"
		switch c.Status {
		case StatusWarn:
			badge = "[WARN]"
		case StatusFail:
			badge = "[FAIL]"
		}
		fmt.Fprintf(&b, "%-6s %-10s %-34s %s\n", badge, c.Category, c.Name, c.Detail)
		if c.Hint != "" {
			fmt.Fprintf(&b, "       -> %s\n", c.Hint)
		}
	}
	fmt.Fprintf(&b, "%s\n", strings.Repeat("-", 66))
	verdict := "HEALTHY"
	if !r.Healthy {
		verdict = "ACTION REQUIRED"
	}
	fmt.Fprintf(&b, "Result: %s (%d passed, %d warnings, %d failed)\n", verdict, r.PassCount, r.WarnCount, r.FailCount)
	return b.String()
}
